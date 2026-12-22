// Package persistqueue implements a FIFO of opaque blocks that keeps the
// newest blocks in memory and spills older ones to disk, similar to the
// persistent queue of vmagent's remote write.
//
// Ordering: disk always holds blocks older than those in memory. Push spills
// the oldest in-memory block to disk when the memory buffer is full, and Peek
// returns disk blocks before memory blocks, so blocks are delivered in push
// order. Close moves the remaining in-memory blocks to disk, again after the
// existing disk blocks, so the order survives a restart.
package persistqueue

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"flashcat.cloud/categraf/pkg/logx"
)

// Backoff after a recoverable disk read error. Variables so tests can shorten
// them.
var (
	readRetryMin = time.Second
	readRetryMax = 30 * time.Second
)

// ErrClosed is returned by Push after Close.
var ErrClosed = errors.New("queue is closed")

type Options struct {
	// Dir is the directory owned by this queue.
	Dir string
	// Name identifies the queue in logs and in metainfo. It must not contain
	// credentials.
	Name string
	// MaxDiskBytes bounds the bytes of chunk files in Dir.
	MaxDiskBytes int64
	// MaxInmemoryBlocks is the number of newest blocks kept in memory before
	// spilling to disk. Zero writes every block to disk.
	MaxInmemoryBlocks int
	// ChunkSize overrides the chunk file size, mainly for tests.
	ChunkSize int64
}

// Item is a block returned by Peek. Pass it back to Ack once it is handled.
type Item struct {
	Data []byte

	fromDisk bool
	pos      position
	memID    uint64
}

type Stats struct {
	DiskPendingBytes  int64
	DiskBytes         int64
	MemoryBlocks      int64
	MemoryBytes       int64
	DiskDroppedBytes  int64
	DiskDroppedChunks int64
	CorruptedBytes    int64
	DiskReadErrors    int64
	PushDroppedBlocks int64
	SpilledBlocks     int64
	DiskWriteErrors   int64
}

type Queue struct {
	mu sync.Mutex

	fq     *fileQueue
	name   string
	memMax int

	mem       [][]byte
	memBytes  int64
	memHeadID uint64 // id of mem[0]

	closed bool
	notify chan struct{}

	// The in-memory block handed out by Peek. If it is spilled to disk while
	// being sent, inflightPos records where, so that Ack still consumes it.
	// Peek only returns memory blocks when the disk is empty and spilling
	// always takes the oldest memory block first, so a spilled in-flight
	// block is always the first block on disk.
	inflight       bool
	inflightID     uint64
	inflightOnDisk bool
	inflightPos    position

	pushDropped   atomic.Int64
	spilled       atomic.Int64
	diskWriteErrs atomic.Int64
}

func Open(opts Options) (*Queue, error) {
	if opts.MaxInmemoryBlocks < 0 {
		opts.MaxInmemoryBlocks = 0
	}
	fq, err := openFileQueue(opts.Dir, opts.Name, opts.MaxDiskBytes, opts.ChunkSize)
	if err != nil {
		return nil, err
	}
	return &Queue{
		fq:     fq,
		name:   opts.Name,
		memMax: opts.MaxInmemoryBlocks,
		notify: make(chan struct{}, 1),
	}, nil
}

func (q *Queue) signal() {
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

// Push appends a block. The queue keeps a reference to data; callers must not
// modify it afterwards. Push never blocks on the network.
func (q *Queue) Push(data []byte) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		q.pushDropped.Add(1)
		return ErrClosed
	}

	for len(q.mem) > 0 && len(q.mem) >= q.memMax {
		q.spillOldestLocked()
	}
	if q.memMax == 0 {
		if _, err := q.fq.append(data); err != nil {
			q.pushDropped.Add(1)
			q.diskWriteErrs.Add(1)
			return err
		}
		q.signal()
		return nil
	}

	q.mem = append(q.mem, data)
	q.memBytes += int64(len(data))
	q.signal()
	return nil
}

func (q *Queue) popMemLocked() []byte {
	b := q.mem[0]
	q.mem[0] = nil
	q.mem = q.mem[1:]
	q.memBytes -= int64(len(b))
	q.memHeadID++
	if len(q.mem) == 0 {
		q.mem = nil
	}
	return b
}

// spillOldestLocked moves the oldest in-memory block to disk. It returns false
// when the write failed and the block was dropped.
func (q *Queue) spillOldestLocked() bool {
	id := q.memHeadID
	b := q.popMemLocked()
	pos, err := q.fq.append(b)
	if err != nil {
		q.pushDropped.Add(1)
		q.diskWriteErrs.Add(1)
		logx.Warnf("writer queue %s: drop block of %d bytes, write to disk failed: %v", q.name, len(b), err)
		return false
	}
	q.spilled.Add(1)
	if q.inflight && !q.inflightOnDisk && q.inflightID == id {
		q.inflightOnDisk = true
		q.inflightPos = pos
	}
	return true
}

// tryPeekLocked returns the oldest block: disk first, then memory. A disk read
// error returns err without falling back to memory, which would break the
// order.
func (q *Queue) tryPeekLocked() (Item, bool, error) {
	data, pos, ok, err := q.fq.peek()
	if err != nil {
		return Item{}, false, err
	}
	if ok {
		return Item{Data: data, fromDisk: true, pos: pos}, true, nil
	}
	if len(q.mem) > 0 {
		q.inflight, q.inflightID, q.inflightOnDisk = true, q.memHeadID, false
		return Item{Data: q.mem[0], memID: q.memHeadID}, true, nil
	}
	return Item{}, false, nil
}

// TryPeek returns the oldest block without blocking. It returns false when the
// queue is empty or the oldest disk block cannot be read right now.
func (q *Queue) TryPeek() (Item, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return Item{}, false
	}
	it, ok, _ := q.tryPeekLocked()
	return it, ok
}

// Peek waits for the oldest block. It returns false once stop is closed or the
// queue is closed.
//
// A recoverable disk read error keeps the read position: Peek logs it and
// retries with backoff until the read succeeds, stop is closed or the queue is
// closed.
func (q *Queue) Peek(stop <-chan struct{}) (Item, bool) {
	backoff := time.Duration(0)
	for {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return Item{}, false
		}
		it, ok, err := q.tryPeekLocked()
		if !ok && err == nil {
			// Idle: persist the reader position so a restart does not resend.
			if err := q.fq.flushMeta(); err != nil {
				logx.Warnf("writer queue %s: %v", q.name, err)
			}
		}
		q.mu.Unlock()
		if ok {
			return it, true
		}
		if err != nil {
			if backoff == 0 {
				backoff = readRetryMin
			} else if backoff *= 2; backoff > readRetryMax {
				backoff = readRetryMax
			}
			logx.Warnf("writer queue %s: read from disk failed, keep position and retry in %s: %v", q.name, backoff, err)
			t := time.NewTimer(backoff)
			select {
			case <-stop:
				t.Stop()
				return Item{}, false
			case <-t.C:
			}
			continue
		}
		backoff = 0
		select {
		case <-stop:
			return Item{}, false
		case <-q.notify:
		}
	}
}

// IsHead reports whether it, returned by Peek, is still the oldest block in
// the queue. It is false once the block was removed: dropped by the disk
// limit, dropped because spilling it to disk failed, or acknowledged. A sender
// retrying a block calls it before every retry and peeks again when it is
// false, so a block the disk limit already dropped does not hold up newer
// blocks.
func (q *Queue) IsHead(it Item) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false
	}
	if it.fromDisk {
		return q.fq.isHead(it.pos)
	}
	if !q.inflight || q.inflightID != it.memID {
		return false
	}
	if q.inflightOnDisk {
		return q.fq.isHead(q.inflightPos)
	}
	return len(q.mem) > 0 && q.memHeadID == it.memID
}

// Ack removes the block returned by Peek. It is a no-op if the block was
// already removed, e.g. dropped because of the disk limit or spilled to disk.
func (q *Queue) Ack(it Item) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	if it.fromDisk {
		q.fq.ack(it.pos)
		return
	}
	if q.inflight && q.inflightID == it.memID {
		onDisk, pos := q.inflightOnDisk, q.inflightPos
		q.inflight, q.inflightOnDisk = false, false
		if onDisk {
			q.fq.ack(pos)
			return
		}
	}
	if len(q.mem) > 0 && q.memHeadID == it.memID {
		q.popMemLocked()
	}
}

func (q *Queue) Stats() Stats {
	q.mu.Lock()
	defer q.mu.Unlock()
	return Stats{
		DiskPendingBytes:  q.fq.pendingBytes(),
		DiskBytes:         q.fq.diskBytes,
		MemoryBlocks:      int64(len(q.mem)),
		MemoryBytes:       q.memBytes,
		DiskDroppedBytes:  q.fq.droppedBytes,
		DiskDroppedChunks: q.fq.droppedChunks,
		CorruptedBytes:    q.fq.corruptedBytes,
		DiskReadErrors:    q.fq.readErrors,
		PushDroppedBlocks: q.pushDropped.Load(),
		SpilledBlocks:     q.spilled.Load(),
		DiskWriteErrors:   q.diskWriteErrs.Load(),
	}
}

// Close writes in-memory blocks to disk and releases the directory. Blocks
// returned by Peek but not acknowledged stay in the queue.
func (q *Queue) Close() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return nil
	}
	var moved, dropped int
	for len(q.mem) > 0 {
		if q.spillOldestLocked() {
			moved++
		} else {
			dropped++
		}
	}
	q.closed = true
	if moved > 0 {
		logx.Infof("writer queue %s: moved %d in-memory blocks to disk on close", q.name, moved)
	}
	if dropped > 0 {
		logx.Warnf("writer queue %s: dropped %d in-memory blocks on close, write to disk failed", q.name, dropped)
	}
	err := q.fq.close()
	close(q.notify)
	return err
}

// Reconfigure retains the open files and all pending blocks. Lower limits
// apply to subsequent pushes, never evict data merely for a config change.
func (q *Queue) Reconfigure(opts Options) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.memMax = max(0, opts.MaxInmemoryBlocks)
	if q.name != opts.Name {
		q.name, q.fq.name = opts.Name, opts.Name
		q.fq.metaDirty = true
	}
	q.fq.maxBytes = opts.MaxDiskBytes
	q.fq.chunkSize = chunkSizeFor(opts.MaxDiskBytes)
}

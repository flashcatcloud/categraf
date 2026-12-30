//go:build !no_logs

package spool

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"os"
	"slices"
	"sync"
	"time"
)

const (
	// Bound directory scans and the resident index independently of bytes.
	MaxBatches = 16384
	staging    = ".spool-v1-staging"
)

var (
	ErrEmpty   = errors.New("log spool is empty")
	ErrFull    = errors.New("log spool is full")
	ErrBusy    = errors.New("log spool in use")
	ErrRevoked = errors.New("log spool target is not authorized")
)

type entry struct {
	name      string
	seq       uint64
	size      int64
	pending   uint8
	published time.Time
}

type Queue struct {
	mu          sync.Mutex
	root        *os.Root
	dir         *os.File
	syncFile    func(*os.File) error
	limit, used int64
	entries     []entry
	busy        bool
	failed      error
}

// Open requires an existing, private, dedicated directory on local storage.
// Recovery validates all committed batches before permitting any replay.
func Open(path string, limit int64) (*Queue, error) {
	return OpenAuthorized(path, limit, nil)
}

// OpenAuthorized checks the whole backlog under the directory lock before
// allowing any new input, including batches behind a still-authorized head.
func OpenAuthorized(path string, limit int64, allow func(ID, []ID) bool) (*Queue, error) {
	if limit <= 0 {
		return nil, ErrInvalid
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	dir, err := root.Open(".")
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	q := &Queue{root: root, dir: dir, limit: limit, syncFile: (*os.File).Sync}
	if err := q.recover(allow); err != nil {
		_ = q.Close()
		return nil, err
	}
	return q, nil
}

func (q *Queue) recover(allow func(ID, []ID) bool) error {
	if err := lock(q.dir); err != nil {
		return err
	}
	info, err := q.dir.Stat()
	if err != nil {
		return err
	}
	if info.Mode().Perm() != 0700 {
		return errors.New("log spool requires a private directory (0700)")
	}
	var files []os.DirEntry
	for {
		chunk, err := q.dir.ReadDir(256)
		files = append(files, chunk...)
		if len(files) > MaxBatches+1 {
			return ErrFull
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	var staged bool
	for _, file := range files {
		info, err := file.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			return ErrCorrupt
		}
		if file.Name() == staging {
			staged = true
			continue
		}
		e := entry{name: file.Name(), size: info.Size(), published: info.ModTime()}
		var sum uint32
		if _, err := fmt.Sscanf(e.name, "v1-%016x-%02x-%08x.batch", &e.seq, &e.pending, &sum); err != nil || e.seq == 0 {
			return ErrCorrupt
		}
		if len(q.entries) >= MaxBatches || e.size > q.limit-q.used {
			return ErrFull
		}
		b, _, err := q.read(e)
		if err == nil && allow != nil && !allow(b.Policy, b.Targets) {
			return ErrRevoked
		}
		if err != nil {
			return err
		}
		q.entries = append(q.entries, e)
		q.used += e.size
	}
	slices.SortFunc(q.entries, func(a, b entry) int { return cmp.Compare(a.seq, b.seq) })
	for i := 1; i < len(q.entries); i++ {
		if q.entries[i].seq != q.entries[i-1].seq+1 {
			return ErrCorrupt
		}
	}
	if staged {
		if err := q.root.Remove(staging); err != nil {
			return err
		}
	}
	return q.syncFile(q.dir)
}

func (q *Queue) read(e entry) (Batch, []byte, error) {
	if e.size <= 0 || e.size > MaxBatchBytes {
		return Batch{}, nil, ErrCorrupt
	}
	f, err := q.root.Open(e.name)
	if err != nil {
		return Batch{}, nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return Batch{}, nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != e.size {
		return Batch{}, nil, ErrCorrupt
	}
	data := make([]byte, e.size)
	if _, err := io.ReadFull(f, data); err != nil {
		return Batch{}, nil, err
	}
	if filename(e.seq, e.pending, data) != e.name {
		return Batch{}, nil, ErrCorrupt
	}
	b, err := decode(data, e.pending)
	return b, data, err
}

// Usage counts committed file lengths, not filesystem allocation units.
func (q *Queue) Usage() (int, int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.entries), q.used
}

// Oldest reports the publication time of the head, including across restarts.
func (q *Queue) Oldest() time.Time {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.entries) == 0 {
		return time.Time{}
	}
	return q.entries[0].published
}

// Append returns nil only after both contents and directory entry are
// durable. On an ambiguous I/O failure callers must not commit the source
// offset. Reopen the queue to establish which operations survived.
func (q *Queue) Append(b Batch) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.failed != nil {
		return q.failed
	}
	size, err := b.size()
	if err != nil {
		return err
	}
	if int64(size) > q.limit {
		return ErrTooLarge
	}
	if len(q.entries) >= MaxBatches || int64(size) > q.limit-q.used {
		return ErrFull
	}
	seq := uint64(1)
	if n := len(q.entries); n > 0 {
		seq = q.entries[n-1].seq + 1
		if seq == 0 {
			return ErrFull
		}
	}
	data := b.encode(size)
	mask := uint8(1<<len(b.Targets) - 1)
	e := entry{name: filename(seq, mask, data), seq: seq, size: int64(size), pending: mask, published: time.Now()}
	if err := q.publish(e.name, data); err != nil {
		q.failed = err
		return err
	}
	q.entries = append(q.entries, e)
	q.used += e.size
	return nil
}

func (q *Queue) publish(name string, data []byte) error {
	f, err := q.root.OpenFile(staging, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = q.syncFile(f)
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := q.root.Rename(staging, name); err != nil {
		return err
	}
	return q.syncFile(q.dir)
}

// Resolve must reauthorize both IDs against the active configuration. It
// receives no payload. A nil result leaves the entire head in place.
type Resolve func(policy, target ID) Deliver

// Deliver must wait for all remote acknowledgements for this destination.
// Records are read-only and valid only during the call.
type Deliver func(context.Context, [][]byte) error

// ReplayOne delivers one pending destination of the oldest batch. Network
// waits do not hold the queue mutex, so collection can continue up to limit.
// A failed attempt can duplicate a remotely accepted prefix on retry.
func (q *Queue) ReplayOne(ctx context.Context, resolve Resolve) error {
	q.mu.Lock()
	if q.failed != nil {
		err := q.failed
		q.mu.Unlock()
		return err
	}
	if q.busy {
		q.mu.Unlock()
		return ErrBusy
	}
	if len(q.entries) == 0 {
		q.mu.Unlock()
		return ErrEmpty
	}
	q.busy = true
	e := q.entries[0]
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		q.busy = false
		q.mu.Unlock()
	}()

	b, data, err := q.read(e)
	if err != nil {
		q.mu.Lock()
		q.failed = err
		q.mu.Unlock()
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if resolve == nil {
		return ErrRevoked
	}
	send := resolve(b.Policy, b.Targets[bits.TrailingZeros8(e.pending)])
	if send == nil {
		return ErrRevoked
	}
	// Compute the new checksum before handing slices to a transport.
	next := e
	next.pending &= next.pending - 1
	if next.pending != 0 {
		next.name = filename(next.seq, next.pending, data)
	}
	if err := send(ctx, b.Records); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.failed != nil {
		return q.failed
	}
	if err := q.advance(e.name, next); err != nil {
		q.failed = err
		return err
	}
	return nil
}

// Only metadata changes after delivery. A crash before the directory sync
// may repeat a successful destination, but cannot acknowledge the next one.
func (q *Queue) advance(old string, e entry) error {
	if e.pending == 0 {
		if err := q.root.Remove(old); err != nil {
			return err
		}
	} else {
		if err := q.root.Rename(old, e.name); err != nil {
			return err
		}
	}
	if err := q.syncFile(q.dir); err != nil {
		return err
	}
	if e.pending != 0 {
		q.entries[0] = e
	} else {
		q.used -= e.size
		q.entries[0] = entry{}
		q.entries = q.entries[1:]
	}
	return nil
}

// Close never releases the directory lock under an active callback.
func (q *Queue) Close() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.busy {
		return ErrBusy
	}
	if q.dir == nil {
		return nil
	}
	err := errors.Join(q.root.Close(), q.dir.Close())
	q.dir = nil
	q.failed = os.ErrClosed
	return err
}

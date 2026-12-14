package persistqueue

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"
)

const (
	// blockHeaderSize is the size of the per-block header: 4 bytes payload
	// length followed by 4 bytes CRC32-C of the payload, both little endian.
	blockHeaderSize = 8

	// MaxBlockSize is the largest payload accepted by the queue. Larger
	// length fields found on disk are treated as corruption.
	MaxBlockSize = 64 << 20

	metainfoFile = "metainfo.json"
	lockFile     = "flock.lock"

	chunkNameLen = 16

	minChunkSize = 64 << 10
	maxChunkSize = 64 << 20

	metainfoFlushInterval = time.Second

	// reclaimSize is the size from which a fully consumed writer chunk is
	// deleted right away instead of waiting for the next rollover, so disk
	// space is returned soon after a backlog has been sent.
	reclaimSize = 1 << 20
)

var (
	crcTable = crc32.MakeTable(crc32.Castagnoli)

	// ErrBlockTooLarge is returned when a block can never fit into the disk
	// usage limit or exceeds MaxBlockSize.
	ErrBlockTooLarge = errors.New("block is larger than the queue limit")
)

type chunkInfo struct {
	seq  uint64
	size int64
}

type metainfo struct {
	// Writer is the redacted writer address, kept only for operators who
	// inspect the directory. It never contains credentials.
	Writer       string `json:"writer"`
	ReaderChunk  uint64 `json:"reader_chunk"`
	ReaderOffset int64  `json:"reader_offset"`
}

// position identifies a block on disk.
type position struct {
	seq   uint64
	start int64
	end   int64
}

// fileQueue is a FIFO of blocks persisted in fixed-size chunk files.
//
// Layout of dir:
//
//	metainfo.json     reader position, flushed at most once per second and on close
//	flock.lock        exclusive lock held while the queue is open
//	0000000000000001  chunk files named by a monotonically increasing sequence
//
// Chunks are never modified once sealed. On every open a fresh chunk is
// started for writing, so a block torn by a crash is only ever found at the
// tail of a sealed chunk, where the reader detects it via length/CRC checks
// and skips the rest of that chunk.
//
// Invariant: chunks[0].seq is the chunk the reader is in; the last chunk is the
// one being written. All methods must be called with the owner's lock held.
type fileQueue struct {
	dir       string
	name      string
	maxBytes  int64
	chunkSize int64

	chunks    []chunkInfo
	diskBytes int64 // bytes physically on disk: chunks plus garbage

	// garbage holds chunks that left the queue (read or corrupted) but whose
	// file could not be deleted. They stay counted in diskBytes, so the disk
	// limit holds, and their deletion is retried before unsent data is
	// dropped for space.
	garbage      []chunkInfo
	garbageBytes int64

	wf *os.File // writer chunk (last element of chunks)

	rOff  int64
	rf    *os.File
	rfSeq uint64

	metaDirty     bool
	lastMetaFlush time.Time

	lock *os.File

	droppedBytes   int64
	droppedChunks  int64
	corruptedBytes int64
	readErrors     int64
}

func chunkSizeFor(maxBytes int64) int64 {
	s := maxBytes / 8
	if s > maxChunkSize {
		s = maxChunkSize
	}
	if s < minChunkSize {
		s = minChunkSize
	}
	return s
}

func chunkName(seq uint64) string {
	return fmt.Sprintf("%016x", seq)
}

func openFileQueue(dir, name string, maxBytes, chunkSize int64) (*fileQueue, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create queue dir: %w", err)
	}
	// The directory may have been created earlier with a wider mode or by an
	// older version; tighten it because chunks contain label values in clear.
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("chmod queue dir: %w", err)
	}

	lf, err := lockDir(filepath.Join(dir, lockFile))
	if err != nil {
		return nil, err
	}

	if chunkSize <= 0 {
		chunkSize = chunkSizeFor(maxBytes)
	}
	fq := &fileQueue{
		dir:       dir,
		name:      name,
		maxBytes:  maxBytes,
		chunkSize: chunkSize,
		lock:      lf,
	}
	if err := fq.load(); err != nil {
		fq.closeFiles()
		unlockDir(lf)
		return nil, err
	}
	return fq, nil
}

func (fq *fileQueue) load() error {
	entries, err := os.ReadDir(fq.dir)
	if err != nil {
		return fmt.Errorf("read queue dir: %w", err)
	}
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || len(n) != chunkNameLen {
			continue
		}
		seq, err := strconv.ParseUint(n, 16, 64)
		if err != nil {
			continue
		}
		info, err := e.Info()
		if err != nil {
			return fmt.Errorf("stat chunk %s: %w", n, err)
		}
		fq.chunks = append(fq.chunks, chunkInfo{seq: seq, size: info.Size()})
	}
	sort.Slice(fq.chunks, func(i, j int) bool { return fq.chunks[i].seq < fq.chunks[j].seq })

	var mi metainfo
	hasMeta := false
	if data, err := os.ReadFile(filepath.Join(fq.dir, metainfoFile)); err == nil {
		if err := json.Unmarshal(data, &mi); err != nil {
			log.Printf("W! writer queue %s: ignore broken %s: %v", fq.name, metainfoFile, err)
		} else {
			hasMeta = true
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read %s: %w", metainfoFile, err)
	}

	// Drop chunks the reader already consumed. When the reader chunk itself is
	// missing (deleted after the last metainfo flush, or by hand), continue from
	// the next existing chunk.
	if hasMeta {
		i := 0
		for i < len(fq.chunks) && fq.chunks[i].seq < mi.ReaderChunk {
			fq.diskBytes += fq.chunks[i].size
			fq.releaseChunk(fq.chunks[i])
			i++
		}
		fq.chunks = fq.chunks[i:]
		if len(fq.chunks) > 0 && fq.chunks[0].seq == mi.ReaderChunk && mi.ReaderOffset > 0 {
			fq.rOff = mi.ReaderOffset
			if fq.rOff > fq.chunks[0].size {
				fq.rOff = fq.chunks[0].size
			}
		}
	}

	nextSeq := uint64(1)
	if len(fq.chunks) > 0 {
		nextSeq = fq.chunks[len(fq.chunks)-1].seq + 1
	}
	if hasMeta && mi.ReaderChunk >= nextSeq {
		nextSeq = mi.ReaderChunk + 1
	}
	for _, c := range fq.chunks {
		fq.diskBytes += c.size
	}
	if err := fq.newWriterChunk(nextSeq); err != nil {
		return err
	}
	fq.metaDirty = true
	return fq.flushMeta()
}

func (fq *fileQueue) newWriterChunk(seq uint64) error {
	f, err := os.OpenFile(filepath.Join(fq.dir, chunkName(seq)), os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("create chunk: %w", err)
	}
	if fq.wf != nil {
		_ = fq.wf.Close()
	}
	fq.wf = f
	fq.chunks = append(fq.chunks, chunkInfo{seq: seq})
	return nil
}

func (fq *fileQueue) rollover() error {
	return fq.newWriterChunk(fq.chunks[len(fq.chunks)-1].seq + 1)
}

// removeChunkFile deletes a chunk file. A file that is already gone counts as
// deleted.
func (fq *fileQueue) removeChunkFile(seq uint64) error {
	if err := os.Remove(filepath.Join(fq.dir, chunkName(seq))); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// releaseChunk deletes the file of a chunk that is no longer part of the
// queue and stops counting its bytes. If the file cannot be deleted, the
// chunk becomes garbage: its bytes stay counted and collectGarbage retries.
// c.size must still be included in diskBytes.
func (fq *fileQueue) releaseChunk(c chunkInfo) {
	if err := fq.removeChunkFile(c.seq); err != nil {
		log.Printf("W! writer queue %s: remove chunk %s: %v; its %d bytes still count towards the disk usage limit, will retry",
			fq.name, chunkName(c.seq), err, c.size)
		fq.garbage = append(fq.garbage, c)
		fq.garbageBytes += c.size
		return
	}
	fq.diskBytes -= c.size
}

// collectGarbage retries deleting garbage chunk files. It returns the first
// error; files it could delete are released either way.
func (fq *fileQueue) collectGarbage() error {
	var firstErr error
	kept := fq.garbage[:0]
	for _, c := range fq.garbage {
		if err := fq.removeChunkFile(c.seq); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("remove chunk %s: %w", chunkName(c.seq), err)
			}
			kept = append(kept, c)
			continue
		}
		fq.diskBytes -= c.size
		fq.garbageBytes -= c.size
	}
	clear(fq.garbage[len(kept):])
	fq.garbage = kept
	return firstErr
}

// closeReaderOf closes the reader file if it is open on chunk seq, so the file
// can be deleted (Windows refuses to delete an open file).
func (fq *fileQueue) closeReaderOf(seq uint64) {
	if fq.rf != nil && fq.rfSeq == seq {
		_ = fq.rf.Close()
		fq.rf = nil
	}
}

// popFirstChunk takes the reader chunk off the queue and moves the reader to
// the start of the next one, without touching its file or diskBytes. The
// caller guarantees len(chunks) > 1.
func (fq *fileQueue) popFirstChunk() chunkInfo {
	c := fq.chunks[0]
	fq.chunks[0] = chunkInfo{}
	fq.chunks = fq.chunks[1:]
	fq.rOff = 0
	fq.metaDirty = true
	return c
}

// dropFirstChunk removes the reader chunk once the reader is done with it
// (read to the end or corrupted) and moves the reader to the start of the next
// one. The caller guarantees len(chunks) > 1.
func (fq *fileQueue) dropFirstChunk() {
	fq.closeReaderOf(fq.chunks[0].seq)
	fq.releaseChunk(fq.popFirstChunk())
}

func (fq *fileQueue) writerChunk() *chunkInfo {
	return &fq.chunks[len(fq.chunks)-1]
}

// pendingBytes returns the bytes not yet consumed by the reader.
func (fq *fileQueue) pendingBytes() int64 {
	return fq.diskBytes - fq.garbageBytes - fq.rOff
}

// append writes one block. When the disk usage limit would be exceeded, the
// oldest chunks are deleted first, so disk usage never exceeds maxBytes. If
// a chunk file cannot be deleted, the block is not written and the queue is
// left as it was, so the unsent data in that chunk is kept and nothing is
// counted as freed that is still on disk.
func (fq *fileQueue) append(data []byte) (position, error) {
	need := int64(blockHeaderSize + len(data))
	if len(data) > MaxBlockSize || need > fq.maxBytes {
		return position{}, ErrBlockTooLarge
	}

	w := fq.writerChunk()
	if w.size > 0 && w.size+need > fq.chunkSize {
		if err := fq.rollover(); err != nil {
			return position{}, err
		}
		fq.skipDrained()
	}

	for fq.diskBytes+need > fq.maxBytes {
		if len(fq.garbage) > 0 {
			// Chunks already read go first; they hold no unsent data.
			if err := fq.collectGarbage(); err != nil && fq.diskBytes+need > fq.maxBytes {
				return position{}, fmt.Errorf("free disk space: %w", err)
			}
			continue
		}
		if len(fq.chunks) == 1 {
			if err := fq.rollover(); err != nil {
				return position{}, err
			}
		}
		c := fq.chunks[0]
		fq.closeReaderOf(c.seq)
		if err := fq.removeChunkFile(c.seq); err != nil {
			return position{}, fmt.Errorf("free disk space: remove oldest chunk %s: %w", chunkName(c.seq), err)
		}
		lost := c.size - fq.rOff
		seq := c.seq
		fq.popFirstChunk()
		fq.diskBytes -= c.size
		fq.droppedBytes += lost
		fq.droppedChunks++
		log.Printf("W! writer queue %s: disk usage limit %d bytes reached, dropped oldest chunk %s with %d unsent bytes",
			fq.name, fq.maxBytes, chunkName(seq), lost)
	}

	buf := make([]byte, need)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(data)))
	binary.LittleEndian.PutUint32(buf[4:8], crc32.Checksum(data, crcTable))
	copy(buf[blockHeaderSize:], data)

	w = fq.writerChunk()
	n, err := fq.wf.Write(buf)
	if err != nil {
		// A partial write leaves garbage at the tail of this chunk. Seal it with
		// its real size so the reader skips the torn block, and write the next
		// block into a fresh chunk.
		w.size += int64(n)
		fq.diskBytes += int64(n)
		if rerr := fq.rollover(); rerr != nil {
			log.Printf("W! writer queue %s: rollover after write error: %v", fq.name, rerr)
		}
		return position{}, fmt.Errorf("write chunk: %w", err)
	}
	pos := position{seq: w.seq, start: w.size, end: w.size + need}
	w.size += need
	fq.diskBytes += need
	return pos, nil
}

// peek returns the oldest unread block without consuming it. ok is false when
// the queue is empty.
// peek returns the oldest block on disk. Only damage that is certain to be
// permanent skips data: a missing chunk file, a block running past the end of
// the file, an invalid length or a checksum mismatch. Any other open or read
// error (permissions, EIO, too many open files) returns err and keeps the
// read position, so the caller can retry later without losing the chunk.
func (fq *fileQueue) peek() (data []byte, pos position, ok bool, err error) {
	for {
		c := fq.chunks[0]
		if fq.rOff >= c.size {
			if len(fq.chunks) == 1 {
				return nil, position{}, false, nil
			}
			fq.dropFirstChunk()
			continue
		}

		if fq.rf == nil || fq.rfSeq != c.seq {
			if fq.rf != nil {
				_ = fq.rf.Close()
				fq.rf = nil
			}
			f, err := os.Open(filepath.Join(fq.dir, chunkName(c.seq)))
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					fq.skipCorrupted(fmt.Sprintf("open chunk: %v", err))
					continue
				}
				return nil, position{}, false, fq.readFailed(fmt.Errorf("open chunk %s: %w", chunkName(c.seq), err))
			}
			fq.rf, fq.rfSeq = f, c.seq
		}

		remain := c.size - fq.rOff
		if remain < blockHeaderSize {
			fq.skipCorrupted("truncated block header")
			continue
		}
		var hdr [blockHeaderSize]byte
		if _, err := fq.rf.ReadAt(hdr[:], fq.rOff); err != nil {
			if isShortRead(err) {
				fq.skipCorrupted(fmt.Sprintf("read block header: %v", err))
				continue
			}
			return nil, position{}, false, fq.readFailed(fmt.Errorf("read chunk %s: %w", chunkName(c.seq), err))
		}
		n := int64(binary.LittleEndian.Uint32(hdr[0:4]))
		sum := binary.LittleEndian.Uint32(hdr[4:8])
		if n == 0 || n > MaxBlockSize || blockHeaderSize+n > remain {
			fq.skipCorrupted(fmt.Sprintf("invalid block length %d", n))
			continue
		}
		buf := make([]byte, n)
		if _, err := fq.rf.ReadAt(buf, fq.rOff+blockHeaderSize); err != nil {
			if isShortRead(err) {
				fq.skipCorrupted(fmt.Sprintf("read block: %v", err))
				continue
			}
			return nil, position{}, false, fq.readFailed(fmt.Errorf("read chunk %s: %w", chunkName(c.seq), err))
		}
		if crc32.Checksum(buf, crcTable) != sum {
			fq.skipCorrupted("checksum mismatch")
			continue
		}
		return buf, position{seq: c.seq, start: fq.rOff, end: fq.rOff + blockHeaderSize + n}, true, nil
	}
}

// isShortRead reports whether a read stopped at the end of the file, i.e. the
// file is shorter than the queue expects.
func isShortRead(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// readFailed records a recoverable read error. The reader file is closed so
// the next attempt reopens it, e.g. after its permissions are fixed.
func (fq *fileQueue) readFailed(err error) error {
	fq.readErrors++
	if fq.rf != nil {
		_ = fq.rf.Close()
		fq.rf = nil
	}
	return err
}

// skipDrained removes leading chunks the reader has fully consumed, keeping
// the writer chunk.
func (fq *fileQueue) skipDrained() {
	for len(fq.chunks) > 1 && fq.rOff >= fq.chunks[0].size {
		fq.dropFirstChunk()
	}
}

// skipCorrupted abandons the rest of the reader chunk. Blocks carry no sync
// marker, so nothing after a bad header can be located reliably.
func (fq *fileQueue) skipCorrupted(reason string) {
	c := fq.chunks[0]
	lost := c.size - fq.rOff
	fq.corruptedBytes += lost
	log.Printf("W! writer queue %s: chunk %s is corrupted at offset %d (%s), skipped %d bytes",
		fq.name, chunkName(c.seq), fq.rOff, reason, lost)
	if len(fq.chunks) == 1 {
		// Corruption inside the chunk we are writing (e.g. changed by hand):
		// start a new writer chunk so this one can be discarded.
		if err := fq.rollover(); err != nil {
			log.Printf("W! writer queue %s: rollover after corruption: %v", fq.name, err)
			fq.rOff = c.size
			return
		}
	}
	fq.dropFirstChunk()
}

// isHead reports whether pos is the oldest unread block.
func (fq *fileQueue) isHead(pos position) bool {
	// A block written after the reader drained its chunk lands in a later
	// chunk; move past drained chunks first so its position can match.
	// Positions in chunks dropped by the disk limit still never match.
	fq.skipDrained()
	return len(fq.chunks) > 0 && fq.chunks[0].seq == pos.seq && fq.rOff == pos.start
}

// ack consumes the block at pos if it is still the oldest one.
func (fq *fileQueue) ack(pos position) {
	if !fq.isHead(pos) {
		return
	}
	fq.rOff = pos.end
	fq.metaDirty = true
	if fq.rOff >= fq.chunks[0].size {
		if len(fq.chunks) > 1 {
			fq.dropFirstChunk()
		} else if fq.chunks[0].size >= reclaimSize {
			if err := fq.rollover(); err == nil {
				fq.dropFirstChunk()
			} else {
				log.Printf("W! writer queue %s: rollover to reclaim disk: %v", fq.name, err)
			}
		}
	}
	if time.Since(fq.lastMetaFlush) >= metainfoFlushInterval {
		if err := fq.flushMeta(); err != nil {
			log.Printf("W! writer queue %s: %v", fq.name, err)
		}
	}
}

func (fq *fileQueue) flushMeta() error {
	if !fq.metaDirty {
		return nil
	}
	data, err := json.Marshal(metainfo{
		Writer:       fq.name,
		ReaderChunk:  fq.chunks[0].seq,
		ReaderOffset: fq.rOff,
	})
	if err != nil {
		return err
	}
	tmp := filepath.Join(fq.dir, metainfoFile+".tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", metainfoFile, err)
	}
	if err := os.Rename(tmp, filepath.Join(fq.dir, metainfoFile)); err != nil {
		return fmt.Errorf("rename %s: %w", metainfoFile, err)
	}
	fq.metaDirty = false
	fq.lastMetaFlush = time.Now()
	return nil
}

func (fq *fileQueue) closeFiles() {
	if fq.wf != nil {
		_ = fq.wf.Close()
		fq.wf = nil
	}
	if fq.rf != nil {
		_ = fq.rf.Close()
		fq.rf = nil
	}
}

func (fq *fileQueue) close() error {
	var err error
	if len(fq.chunks) > 0 {
		err = fq.flushMeta()
	}
	fq.closeFiles()
	unlockDir(fq.lock)
	fq.lock = nil
	return err
}

// ChunkBytes returns the total size of the chunk files in a queue directory
// without opening the queue.
func ChunkBytes(dir string) int64 {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	var n int64
	for _, e := range entries {
		if e.IsDir() || len(e.Name()) != chunkNameLen {
			continue
		}
		if _, err := strconv.ParseUint(e.Name(), 16, 64); err != nil {
			continue
		}
		if info, err := e.Info(); err == nil {
			n += info.Size()
		}
	}
	return n
}

// ReadMetainfoWriter returns the writer name recorded in a queue directory,
// used to report directories that no configured writer owns any more.
func ReadMetainfoWriter(dir string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(dir, metainfoFile))
	if err != nil {
		return "", false
	}
	var mi metainfo
	if json.Unmarshal(data, &mi) != nil {
		return "", false
	}
	return mi.Writer, true
}

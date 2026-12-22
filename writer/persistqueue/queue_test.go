package persistqueue

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"flashcat.cloud/categraf/pkg/logx"
)

func block(i int, size int) []byte {
	b := bytes.Repeat([]byte{byte(i)}, size)
	copy(b, fmt.Sprintf("%08d", i))
	return b
}

func blockID(t *testing.T, b []byte) int {
	t.Helper()
	var id int
	if _, err := fmt.Sscanf(string(b[:8]), "%08d", &id); err != nil {
		t.Fatalf("bad block %q: %v", b[:8], err)
	}
	return id
}

func openQ(t *testing.T, dir string, maxDisk int64, mem int, chunk int64) *Queue {
	t.Helper()
	q, err := Open(Options{Dir: dir, Name: "test", MaxDiskBytes: maxDisk, MaxInmemoryBlocks: mem, ChunkSize: chunk})
	if err != nil {
		t.Fatal(err)
	}
	return q
}

// drain reads and acks everything currently in the queue.
func drain(t *testing.T, q *Queue) []int {
	t.Helper()
	var ids []int
	for {
		it, ok := q.TryPeek()
		if !ok {
			return ids
		}
		ids = append(ids, blockID(t, it.Data))
		q.Ack(it)
	}
}

func seq(from, to int) []int {
	var r []int
	for i := from; i < to; i++ {
		r = append(r, i)
	}
	return r
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func chunkFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var r []string
	for _, e := range entries {
		if len(e.Name()) == chunkNameLen {
			r = append(r, e.Name())
		}
	}
	sort.Strings(r)
	return r
}

func dirChunkBytes(t *testing.T, dir string) int64 {
	t.Helper()
	var n int64
	for _, f := range chunkFiles(t, dir) {
		st, err := os.Stat(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		n += st.Size()
	}
	return n
}

func TestMemoryOnlyNoDiskWrites(t *testing.T) {
	dir := t.TempDir()
	q := openQ(t, dir, 1<<20, 10, 0)
	for i := 0; i < 5; i++ {
		if err := q.Push(block(i, 100)); err != nil {
			t.Fatal(err)
		}
	}
	if got := drain(t, q); !equalInts(got, seq(0, 5)) {
		t.Fatalf("got %v", got)
	}
	if n := dirChunkBytes(t, dir); n != 0 {
		t.Fatalf("expected no chunk data, got %d bytes", n)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSpillPreservesOrder(t *testing.T) {
	dir := t.TempDir()
	q := openQ(t, dir, 10<<20, 3, 4096)
	for i := 0; i < 100; i++ {
		if err := q.Push(block(i, 500)); err != nil {
			t.Fatal(err)
		}
	}
	st := q.Stats()
	if st.MemoryBlocks != 3 || st.SpilledBlocks != 97 {
		t.Fatalf("unexpected stats %+v", st)
	}
	// interleave reads and pushes
	var got []int
	for i := 0; i < 50; i++ {
		it, ok := q.TryPeek()
		if !ok {
			t.Fatal("empty")
		}
		got = append(got, blockID(t, it.Data))
		q.Ack(it)
	}
	for i := 100; i < 120; i++ {
		_ = q.Push(block(i, 500))
	}
	got = append(got, drain(t, q)...)
	if !equalInts(got, seq(0, 120)) {
		t.Fatalf("order broken: %v", got)
	}
	_ = q.Close()
	if n := len(chunkFiles(t, dir)); n > 2 {
		t.Fatalf("consumed chunks not removed: %d left", n)
	}
}

func TestRestartKeepsUnsentInOrder(t *testing.T) {
	dir := t.TempDir()
	q := openQ(t, dir, 10<<20, 5, 4096)
	for i := 0; i < 30; i++ {
		_ = q.Push(block(i, 300))
	}
	// consume a few, leave one peeked but not acked (in flight at shutdown)
	for i := 0; i < 10; i++ {
		it, _ := q.TryPeek()
		q.Ack(it)
	}
	if it, ok := q.TryPeek(); !ok || blockID(t, it.Data) != 10 {
		t.Fatal("unexpected head")
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	if err := q.Push(block(99, 10)); err != ErrClosed {
		t.Fatalf("push after close: %v", err)
	}

	q = openQ(t, dir, 10<<20, 5, 4096)
	for i := 30; i < 35; i++ {
		_ = q.Push(block(i, 300))
	}
	if got := drain(t, q); !equalInts(got, seq(10, 35)) {
		t.Fatalf("got %v", got)
	}
	_ = q.Close()
}

func TestCrashWithoutCloseKeepsDiskData(t *testing.T) {
	dir := t.TempDir()
	q := openQ(t, dir, 10<<20, 2, 4096)
	for i := 0; i < 20; i++ {
		_ = q.Push(block(i, 300))
	}
	for i := 0; i < 4; i++ {
		it, _ := q.TryPeek()
		q.Ack(it)
	}
	// Simulate kill -9: no Close, so in-memory blocks (18, 19) are lost and
	// the reader position on disk may be stale. Release the lock by hand.
	q.fq.closeFiles()
	unlockDir(q.fq.lock)

	q2 := openQ(t, dir, 10<<20, 2, 4096)
	got := drain(t, q2)
	_ = q2.Close()
	// Blocks 0..17 were on disk. Up to the 4 acked blocks may be resent
	// because the reader position is flushed at most once per second.
	if len(got) == 0 || got[len(got)-1] != 17 {
		t.Fatalf("got %v", got)
	}
	start := got[0]
	if start > 4 || !equalInts(got, seq(start, 18)) {
		t.Fatalf("got %v", got)
	}
}

func TestDiskLimitDropsOldest(t *testing.T) {
	dir := t.TempDir()
	const limit = 64 << 10
	const chunk = 8 << 10
	q := openQ(t, dir, limit, 0, chunk)
	for i := 0; i < 1000; i++ {
		if err := q.Push(block(i, 1000)); err != nil {
			t.Fatal(err)
		}
		if n := dirChunkBytes(t, dir); n > limit {
			t.Fatalf("disk usage %d exceeds limit %d after block %d", n, limit, i)
		}
	}
	st := q.Stats()
	if st.DiskDroppedBytes == 0 || st.DiskDroppedChunks == 0 {
		t.Fatalf("expected drops, got %+v", st)
	}
	got := drain(t, q)
	if len(got) == 0 || got[len(got)-1] != 999 || !equalInts(got, seq(got[0], 1000)) {
		t.Fatalf("expected newest contiguous suffix, got %v", got)
	}
	if len(got) < 50 {
		t.Fatalf("kept too little: %d blocks", len(got))
	}
	_ = q.Close()
}

func TestDiskLimitWhileReading(t *testing.T) {
	dir := t.TempDir()
	q := openQ(t, dir, 32<<10, 0, 4<<10)
	for i := 0; i < 10; i++ {
		_ = q.Push(block(i, 1000))
	}
	it, ok := q.TryPeek()
	if !ok || blockID(t, it.Data) != 0 {
		t.Fatal("bad head")
	}
	for i := 10; i < 100; i++ {
		_ = q.Push(block(i, 1000))
	}
	// the peeked block was dropped; ack must not consume another block
	before := q.Stats().DiskPendingBytes
	q.Ack(it)
	if after := q.Stats().DiskPendingBytes; after != before {
		t.Fatalf("stale ack consumed data: %d -> %d", before, after)
	}
	got := drain(t, q)
	if got[len(got)-1] != 99 || !equalInts(got, seq(got[0], 100)) {
		t.Fatalf("got %v", got)
	}
	_ = q.Close()
}

func TestBlockLargerThanLimit(t *testing.T) {
	q := openQ(t, t.TempDir(), 1<<10, 0, 0)
	if err := q.Push(make([]byte, 2<<10)); err != ErrBlockTooLarge {
		t.Fatalf("got %v", err)
	}
	if q.Stats().PushDroppedBlocks != 1 {
		t.Fatal("drop not counted")
	}
	_ = q.Close()
}

func TestTruncatedTailIsSkipped(t *testing.T) {
	dir := t.TempDir()
	q := openQ(t, dir, 10<<20, 0, 1<<20)
	for i := 0; i < 10; i++ {
		_ = q.Push(block(i, 1000))
	}
	_ = q.Close()
	files := chunkFiles(t, dir)
	last := filepath.Join(dir, files[len(files)-1])
	st, _ := os.Stat(last)
	// tear the last block in half
	if err := os.Truncate(last, st.Size()-500); err != nil {
		t.Fatal(err)
	}

	q = openQ(t, dir, 10<<20, 0, 1<<20)
	for i := 10; i < 15; i++ {
		_ = q.Push(block(i, 1000))
	}
	got := drain(t, q)
	want := append(seq(0, 9), seq(10, 15)...)
	if !equalInts(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if q.Stats().CorruptedBytes != 1008-500 {
		t.Fatalf("corrupted bytes %d", q.Stats().CorruptedBytes)
	}
	_ = q.Close()
}

func TestCorruptedChunkIsSkipped(t *testing.T) {
	dir := t.TempDir()
	q := openQ(t, dir, 10<<20, 0, 4<<10)
	for i := 0; i < 20; i++ {
		_ = q.Push(block(i, 1000))
	}
	_ = q.Close()
	files := chunkFiles(t, dir)
	if len(files) < 3 {
		t.Fatalf("expected several chunks, got %v", files)
	}
	// flip a payload byte in the second block of the first chunk -> checksum mismatch
	first := filepath.Join(dir, files[0])
	data, _ := os.ReadFile(first)
	data[1008+blockHeaderSize+100] ^= 0xff
	if err := os.WriteFile(first, data, 0o600); err != nil {
		t.Fatal(err)
	}
	// garbage length in the second chunk header
	second := filepath.Join(dir, files[1])
	data, _ = os.ReadFile(second)
	data[0], data[1], data[2], data[3] = 0xff, 0xff, 0xff, 0x7f
	_ = os.WriteFile(second, data, 0o600)

	q = openQ(t, dir, 10<<20, 0, 4<<10)
	got := drain(t, q)
	st := q.Stats()
	_ = q.Close()
	// block 0 survives, the rest of chunk 1 and all of chunk 2 are skipped
	if len(got) == 0 || got[0] != 0 || got[len(got)-1] != 19 {
		t.Fatalf("got %v", got)
	}
	for _, id := range got[1:] {
		if id < 8 {
			t.Fatalf("expected corrupted chunks to be skipped, got %v", got)
		}
	}
	if st.CorruptedBytes == 0 {
		t.Fatal("corruption not counted")
	}
}

func TestMissingReaderChunk(t *testing.T) {
	dir := t.TempDir()
	q := openQ(t, dir, 10<<20, 0, 4<<10)
	for i := 0; i < 20; i++ {
		_ = q.Push(block(i, 1000))
	}
	_ = q.Close()
	files := chunkFiles(t, dir)
	_ = os.Remove(filepath.Join(dir, files[0]))
	q = openQ(t, dir, 10<<20, 0, 4<<10)
	got := drain(t, q)
	_ = q.Close()
	if len(got) == 0 || got[len(got)-1] != 19 || !equalInts(got, seq(got[0], 20)) {
		t.Fatalf("got %v", got)
	}
}

// A read error that is not a sign of damage (here: permission denied) must
// keep the chunk and the read position, and reading resumes once it is fixed.
func TestTransientReadErrorKeepsPosition(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs file permissions to be enforced")
	}
	oldMin, oldMax := readRetryMin, readRetryMax
	readRetryMin, readRetryMax = 10*time.Millisecond, 20*time.Millisecond
	defer func() { readRetryMin, readRetryMax = oldMin, oldMax }()

	dir := t.TempDir()
	q := openQ(t, dir, 10<<20, 0, 1<<10)
	for i := 0; i < 3; i++ {
		_ = q.Push(block(i, 1000))
	}
	_ = q.Close()
	files := chunkFiles(t, dir)
	if len(files) < 3 {
		t.Fatalf("expected one chunk per block, got %v", files)
	}
	first := filepath.Join(dir, files[0])
	if err := os.Chmod(first, 0); err != nil {
		t.Fatal(err)
	}

	q = openQ(t, dir, 10<<20, 0, 1<<10)
	defer q.Close()
	for i := 0; i < 3; i++ {
		if _, ok := q.TryPeek(); ok {
			t.Fatal("peek should fail while the chunk is unreadable")
		}
	}
	st := q.Stats()
	if st.DiskReadErrors != 3 || st.CorruptedBytes != 0 {
		t.Fatalf("read errors %d corrupted %d", st.DiskReadErrors, st.CorruptedBytes)
	}
	if _, err := os.Stat(first); err != nil {
		t.Fatalf("unreadable chunk was removed: %v", err)
	}

	// Peek backs off and picks the block up once the file is readable again.
	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = os.Chmod(first, 0o600)
	}()
	stop := make(chan struct{})
	defer close(stop)
	it, ok := q.Peek(stop)
	if !ok || blockID(t, it.Data) != 0 {
		t.Fatalf("peek after recovery: ok=%v", ok)
	}
	q.Ack(it)
	if got := append([]int{0}, drain(t, q)...); !equalInts(got, seq(0, 3)) {
		t.Fatalf("got %v want [0 1 2]", got)
	}
}

// Peek returns when stop is closed while it is backing off.
func TestPeekStopsDuringReadBackoff(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs file permissions to be enforced")
	}
	dir := t.TempDir()
	q := openQ(t, dir, 10<<20, 0, 1<<10)
	_ = q.Push(block(0, 1000))
	_ = q.Close()
	first := filepath.Join(dir, chunkFiles(t, dir)[0])
	_ = os.Chmod(first, 0)
	defer os.Chmod(first, 0o600)

	q = openQ(t, dir, 10<<20, 0, 1<<10)
	defer q.Close()
	stop := make(chan struct{})
	done := make(chan bool)
	go func() {
		_, ok := q.Peek(stop)
		done <- ok
	}()
	time.Sleep(50 * time.Millisecond)
	close(stop)
	select {
	case ok := <-done:
		if ok {
			t.Fatal("peek returned a block")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("peek did not return after stop")
	}
}

func TestGarbageMetainfo(t *testing.T) {
	dir := t.TempDir()
	q := openQ(t, dir, 10<<20, 0, 0)
	_ = q.Push(block(1, 10))
	_ = q.Close()
	_ = os.WriteFile(filepath.Join(dir, metainfoFile), []byte("{not json"), 0o600)
	q = openQ(t, dir, 10<<20, 0, 0)
	if got := drain(t, q); !equalInts(got, []int{1}) {
		t.Fatalf("got %v", got)
	}
	_ = q.Close()
}

func TestPermissionsAndLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix permissions")
	}
	dir := filepath.Join(t.TempDir(), "w")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	q := openQ(t, dir, 10<<20, 0, 0)
	_ = q.Push(block(1, 10))

	if LockSupported {
		if _, err := Open(Options{Dir: dir, Name: "x", MaxDiskBytes: 1 << 20}); err == nil {
			t.Fatal("second open of the same dir must fail")
		}
	}

	st, _ := os.Stat(dir)
	if st.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", st.Mode().Perm())
	}
	_ = q.Close()
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		info, _ := e.Info()
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode %v", e.Name(), info.Mode().Perm())
		}
	}
	if name, ok := ReadMetainfoWriter(dir); !ok || name != "test" {
		t.Fatalf("metainfo writer %q %v", name, ok)
	}
}

func TestPeekBlocksUntilPushOrStop(t *testing.T) {
	q := openQ(t, t.TempDir(), 1<<20, 4, 0)
	stop := make(chan struct{})
	res := make(chan bool)
	go func() {
		_, ok := q.Peek(stop)
		res <- ok
	}()
	_ = q.Push(block(1, 10))
	if !<-res {
		t.Fatal("expected item")
	}
	go func() {
		q2 := openQ(t, t.TempDir(), 1<<20, 4, 0)
		_, ok := q2.Peek(stop)
		res <- ok
	}()
	close(stop)
	if <-res {
		t.Fatal("expected stop")
	}
	_ = q.Close()
}

// A memory block that is spilled to disk while being sent must be consumed by
// its Ack, not sent twice.
func TestInflightSpilledBlockAckedOnce(t *testing.T) {
	q := openQ(t, t.TempDir(), 10<<20, 2, 4096)
	_ = q.Push(block(0, 100))
	it, ok := q.TryPeek()
	if !ok || blockID(t, it.Data) != 0 {
		t.Fatal("bad head")
	}
	for i := 1; i < 10; i++ {
		_ = q.Push(block(i, 100))
	}
	if q.Stats().SpilledBlocks == 0 {
		t.Fatal("expected spill")
	}
	q.Ack(it)
	if got := drain(t, q); !equalInts(got, seq(1, 10)) {
		t.Fatalf("got %v", got)
	}
	_ = q.Close()
}

func TestDrainedWriterChunkIsReclaimed(t *testing.T) {
	dir := t.TempDir()
	q := openQ(t, dir, 100<<20, 0, 64<<20)
	for i := 0; i < 300; i++ {
		_ = q.Push(block(i, 5000))
	}
	if n := dirChunkBytes(t, dir); n < reclaimSize {
		t.Fatalf("expected > 1MiB on disk, got %d", n)
	}
	if got := drain(t, q); !equalInts(got, seq(0, 300)) {
		t.Fatalf("got %d blocks", len(got))
	}
	if n := dirChunkBytes(t, dir); n != 0 {
		t.Fatalf("drained queue still uses %d bytes", n)
	}
	if st := q.Stats(); st.DiskBytes != 0 || st.DiskPendingBytes != 0 {
		t.Fatalf("stats %+v", st)
	}
	_ = q.Push(block(300, 10))
	if got := drain(t, q); !equalInts(got, []int{300}) {
		t.Fatalf("got %v", got)
	}
	_ = q.Close()
}

// The reader has consumed a small writer chunk (not reclaimed, < 1MiB); the
// in-flight memory block is then spilled into a new chunk by a rollover. Its
// Ack must still consume it.
func TestInflightAckAcrossRollover(t *testing.T) {
	q := openQ(t, t.TempDir(), 512<<10, 1, 0) // default chunk size: 64KiB
	_ = q.Push(block(0, 40<<10))
	_ = q.Push(block(1, 40<<10)) // spills block 0
	it, ok := q.TryPeek()
	if !ok || blockID(t, it.Data) != 0 {
		t.Fatal("bad head")
	}
	q.Ack(it) // chunk 1 fully read but kept
	it, ok = q.TryPeek()
	if !ok || blockID(t, it.Data) != 1 {
		t.Fatal("expected in-flight memory block 1")
	}
	_ = q.Push(block(2, 40<<10)) // spills block 1 into a new chunk
	if !q.IsHead(it) {
		t.Fatal("spilled in-flight block must still be the head")
	}
	q.Ack(it)
	if got := drain(t, q); !equalInts(got, []int{2}) {
		t.Fatalf("got %v, want [2]", got)
	}
	_ = q.Close()
}

// A disk block being retried stops being the head once the disk limit drops
// it; peeking again returns the oldest remaining block.
func TestIsHeadDiskBlockDroppedByLimit(t *testing.T) {
	q := openQ(t, t.TempDir(), 32<<10, 0, 4<<10)
	for i := 0; i < 10; i++ {
		_ = q.Push(block(i, 1000))
	}
	it, ok := q.TryPeek()
	if !ok || blockID(t, it.Data) != 0 || !q.IsHead(it) {
		t.Fatal("block 0 must be the head")
	}
	for i := 10; i < 100; i++ {
		_ = q.Push(block(i, 1000))
	}
	if q.IsHead(it) {
		t.Fatal("block 0 was dropped by the disk limit but is still reported as head")
	}
	next, ok := q.TryPeek()
	if !ok || blockID(t, next.Data) == 0 || !q.IsHead(next) {
		t.Fatal("peek after the drop must return a newer head")
	}
	q.Ack(next)
	if q.IsHead(next) {
		t.Fatal("acked block must not be the head")
	}
	_ = q.Close()
}

// An in-flight memory block stays the head after it is spilled to disk, and
// stops being the head once the disk limit drops it.
func TestIsHeadInflightMemoryBlock(t *testing.T) {
	q := openQ(t, t.TempDir(), 32<<10, 2, 4<<10)
	_ = q.Push(block(0, 1000))
	it, ok := q.TryPeek()
	if !ok || blockID(t, it.Data) != 0 || !q.IsHead(it) {
		t.Fatal("in-memory block 0 must be the head")
	}
	_ = q.Push(block(1, 1000))
	_ = q.Push(block(2, 1000)) // spills block 0
	if q.Stats().SpilledBlocks != 1 || !q.IsHead(it) {
		t.Fatalf("spilled in-flight block must still be the head, stats %+v", q.Stats())
	}
	for i := 3; i < 100; i++ {
		_ = q.Push(block(i, 1000))
	}
	if q.Stats().DiskDroppedChunks == 0 {
		t.Fatal("expected the disk limit to drop chunks")
	}
	if q.IsHead(it) {
		t.Fatal("in-flight block dropped by the disk limit is still reported as head")
	}
	q.Ack(it) // stale: must not consume another block
	got := drain(t, q)
	if len(got) == 0 || got[0] == 0 || got[len(got)-1] != 99 || !equalInts(got, seq(got[0], 100)) {
		t.Fatalf("got %v", got)
	}
	_ = q.Close()
}

// TestRandomInterleavings drives push, peek, in-flight spill, rollover,
// eviction, ack and close/reopen in random order and checks that delivered
// blocks are strictly increasing (no duplicates, no reordering) and, without
// eviction, complete.
func TestRandomInterleavings(t *testing.T) {
	for seed := int64(1); seed <= 25; seed++ {
		for _, evict := range []bool{false, true} {
			t.Run(fmt.Sprintf("seed%d_evict%v", seed, evict), func(t *testing.T) {
				rng := rand.New(rand.NewSource(seed))
				dir := t.TempDir()
				limit := int64(64 << 20)
				if evict {
					limit = 256 << 10
				}
				mem := rng.Intn(4)
				chunk := []int64{0, 16 << 10, 48 << 10}[rng.Intn(3)]
				open := func() *Queue { return openQ(t, dir, limit, mem, chunk) }
				q := open()
				next, last := 0, -1
				var delivered []int
				deliver := func(it Item) {
					id := blockID(t, it.Data)
					if id <= last {
						t.Fatalf("delivered %d after %d (history %v)", id, last, tail(delivered))
					}
					last = id
					delivered = append(delivered, id)
				}
				var inflight *Item
				for step := 0; step < 2000; step++ {
					// Push and consume at similar rates so the queue keeps
					// draining to empty, which exercises in-flight memory blocks.
					switch op := rng.Intn(10); {
					case op < 2:
						_ = q.Push(block(next, 1000+rng.Intn(30000)))
						next++
					case op < 5:
						if inflight == nil {
							if it, ok := q.TryPeek(); ok {
								inflight = &it
							}
						}
					case op < 9:
						if inflight != nil {
							// Only count it if Ack consumed it, i.e. the head moved on.
							q.Ack(*inflight)
							if it, ok := q.TryPeek(); !ok || blockID(t, it.Data) != blockID(t, inflight.Data) {
								deliver(*inflight)
							} else if !evict {
								t.Fatalf("ack of %d did not consume it", blockID(t, it.Data))
							}
							inflight = nil
						}
					default:
						if rng.Intn(20) == 0 {
							_ = q.Close()
							q = open()
							inflight = nil
						}
					}
				}
				for {
					it, ok := q.TryPeek()
					if !ok {
						break
					}
					q.Ack(it)
					deliver(it)
				}
				_ = q.Close()
				if !evict && !equalInts(delivered, seq(0, next)) {
					t.Fatalf("incomplete: delivered %d of %d", len(delivered), next)
				}
				if evict && next > 0 && last != next-1 {
					t.Fatalf("newest block %d not delivered (last %d)", next-1, last)
				}
			})
		}
	}
}

func tail(s []int) []int {
	if len(s) > 10 {
		return s[len(s)-10:]
	}
	return s
}

// TestConcurrentPushAndSend runs a producer against a consumer using the
// blocking Peek, with spills and rollovers, and checks order and completeness.
func TestConcurrentPushAndSend(t *testing.T) {
	q := openQ(t, t.TempDir(), 64<<20, 3, 32<<10)
	const n = 5000
	stop := make(chan struct{})
	got := make([]int, 0, n)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for len(got) < n {
			it, ok := q.Peek(stop)
			if !ok {
				return
			}
			if len(got) > 0 && blockID(t, it.Data) <= got[len(got)-1] {
				t.Errorf("out of order: %d after %d", blockID(t, it.Data), got[len(got)-1])
				return
			}
			got = append(got, blockID(t, it.Data))
			if len(got)%7 == 0 {
				time.Sleep(50 * time.Microsecond) // let the producer spill the in-flight block
			}
			q.Ack(it)
		}
	}()
	for i := 0; i < n; i++ {
		_ = q.Push(block(i, 500+i%3000))
	}
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		close(stop)
		<-done
	}
	if !equalInts(got, seq(0, n)) {
		t.Fatalf("delivered %d of %d", len(got), n)
	}
	_ = q.Close()
}

// A block that fits in memory but not on disk is dropped on close; the close
// log reports it as dropped, not as moved to disk.
func TestCloseCountsOnlyBlocksWrittenToDisk(t *testing.T) {
	var buf bytes.Buffer
	logx.SetOutput(&buf)
	defer logx.SetOutput(os.Stderr)

	q := openQ(t, t.TempDir(), 100, 2, 0)
	if err := q.Push(block(0, 200)); err != nil {
		t.Fatal(err)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	if st := q.Stats(); st.PushDroppedBlocks != 1 || st.SpilledBlocks != 0 || st.DiskPendingBytes != 0 {
		t.Fatalf("stats %+v", st)
	}
	out := buf.String()
	if strings.Contains(out, "moved") {
		t.Fatalf("close reported a block moved to disk:\n%s", out)
	}
	if !strings.Contains(out, "dropped 1 in-memory blocks on close") {
		t.Fatalf("close did not report the dropped block:\n%s", out)
	}
}

// When the disk limit must drop the oldest chunk but its file cannot be
// deleted, the new block is refused and the queue is left as it was: disk
// usage stays within the limit, the stats match the files, and the unsent
// chunk survives a restart instead of being counted as dropped.
func TestDiskLimitWhenChunkCannotBeRemoved(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX directory permissions and a non-root user")
	}
	dir := t.TempDir()
	const limit = 64 << 10
	q := openQ(t, dir, limit, 0, 0)
	if err := q.Push(block(0, 40000)); err != nil {
		t.Fatal(err)
	}
	_ = q.Close()

	// Reopening starts an empty writer chunk, so the next block needs no new
	// file, only the removal of the chunk holding block 0.
	q = openQ(t, dir, limit, 0, 0)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := q.Push(block(1, 32000)); err == nil {
		t.Fatal("push must fail when no disk space can be freed")
	}
	if n := dirChunkBytes(t, dir); n > limit {
		t.Fatalf("disk usage %d exceeds limit %d", n, limit)
	}
	st := q.Stats()
	if st.DiskBytes != dirChunkBytes(t, dir) {
		t.Fatalf("stats report %d bytes, files hold %d", st.DiskBytes, dirChunkBytes(t, dir))
	}
	if st.DiskDroppedBytes != 0 || st.PushDroppedBlocks != 1 {
		t.Fatalf("only the new block may be dropped: %+v", st)
	}
	_ = q.Close() // metainfo cannot be written either

	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	q = openQ(t, dir, limit, 0, 0)
	if n := dirChunkBytes(t, dir); n > limit {
		t.Fatalf("disk usage %d exceeds limit %d after restart", n, limit)
	}
	if got := drain(t, q); !equalInts(got, []int{0}) {
		t.Fatalf("got %v, want the unsent block 0", got)
	}
	_ = q.Close()
}

// A chunk the reader finished but could not delete stays counted towards the
// limit, and is deleted before unsent data is dropped for space.
func TestReadChunkThatCannotBeRemoved(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX directory permissions and a non-root user")
	}
	dir := t.TempDir()
	const limit = 64 << 10
	q := openQ(t, dir, limit, 0, 8<<10) // two 3000-byte blocks per chunk
	for i := 0; i < 4; i++ {
		if err := q.Push(block(i, 3000)); err != nil {
			t.Fatal(err)
		}
	}
	first := chunkFiles(t, dir)[0]
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if got := drain(t, q); !equalInts(got, seq(0, 4)) {
		t.Fatalf("got %v", got)
	}
	st := q.Stats()
	if st.DiskBytes != dirChunkBytes(t, dir) || st.DiskPendingBytes != 0 {
		t.Fatalf("stats %+v, files hold %d bytes", st, dirChunkBytes(t, dir))
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	// The garbage chunk and 20 new blocks exceed the limit by one block: the
	// read chunk must go before any unsent one.
	for i := 4; i < 24; i++ {
		if err := q.Push(block(i, 3000)); err != nil {
			t.Fatal(err)
		}
		if n := dirChunkBytes(t, dir); n > limit {
			t.Fatalf("disk usage %d exceeds limit %d after block %d", n, limit, i)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, first)); !os.IsNotExist(err) {
		t.Fatalf("read chunk %s was not deleted: %v", first, err)
	}
	if st := q.Stats(); st.DiskDroppedBytes != 0 || st.DiskBytes != dirChunkBytes(t, dir) {
		t.Fatalf("no unsent data should be dropped, stats %+v, files hold %d bytes", st, dirChunkBytes(t, dir))
	}
	if got := drain(t, q); !equalInts(got, seq(4, 24)) {
		t.Fatalf("got %v", got)
	}
	_ = q.Close()
}

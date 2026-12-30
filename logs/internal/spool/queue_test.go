//go:build !no_logs && (linux || darwin)

package spool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

func privateDir(t testing.TB) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func open(t testing.TB, dir string, limit int64) *Queue {
	t.Helper()
	q, err := Open(dir, limit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := q.Close(); err != nil {
			t.Error(err)
		}
	})
	return q
}

func check(t testing.TB, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func batch() Batch {
	return Batch{Policy: ID{9}, Targets: []ID{{1}, {2}}, Records: [][]byte{[]byte("first"), []byte("second")}}
}

func accept(ID, ID) Deliver {
	return func(context.Context, [][]byte) error { return nil }
}

func TestLockRetriesOnlyInterrupts(t *testing.T) {
	for _, tc := range []struct {
		name         string
		result, want error
	}{
		{"acquired", nil, nil},
		{"contended", syscall.EWOULDBLOCK, ErrBusy},
		{"failed", syscall.EBADF, syscall.EBADF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := lockFD(42, func(fd, flags int) error {
				calls++
				if calls > 3 || fd != 42 || flags != syscall.LOCK_EX|syscall.LOCK_NB {
					t.Fatalf("unexpected flock call %d: fd=%d flags=%d", calls, fd, flags)
				}
				if calls < 3 {
					return syscall.EINTR
				}
				return tc.result
			})
			check(t, err, tc.want)
			if calls != 3 {
				t.Fatalf("got %d flock calls, want 3", calls)
			}
		})
	}
}

func TestCapacityAndPartialReplay(t *testing.T) {
	ctx := t.Context()
	dir := privateDir(t)
	b := batch()
	n, err := b.size()
	check(t, err, nil)
	capacity := int64(n * 2)
	q := open(t, dir, capacity)
	_, err = Open(dir, capacity)
	check(t, err, ErrBusy)
	check(t, q.Append(b), nil)
	b.Records[0][0] = 'n'
	check(t, q.Append(b), nil)
	check(t, q.Append(b), ErrFull)
	check(t, q.ReplayOne(ctx, func(policy, target ID) Deliver {
		if policy != (ID{9}) || target != (ID{1}) {
			t.Fatal("wrong binding")
		}
		return func(_ context.Context, records [][]byte) error {
			if string(records[0]) != "first" || string(records[1]) != "second" {
				t.Fatal("payload changed")
			}
			return nil
		}
	}), nil)
	check(t, q.Append(b), ErrFull)
	check(t, q.Close(), nil)
	check(t, q.Append(b), os.ErrClosed)
	_, err = Open(dir, capacity-1)
	check(t, err, ErrFull)
	q = open(t, dir, capacity)
	if count, used := q.Usage(); count != 2 || used != capacity {
		t.Fatal(count, used)
	}
	check(t, q.ReplayOne(ctx, nil), ErrRevoked)
	denied := errors.New("not authorized")
	for _, outcome := range []error{denied, nil} {
		err = q.ReplayOne(ctx, func(policy, target ID) Deliver {
			if target != (ID{2}) {
				t.Fatal("replayed completed target or passed head")
			}
			return func(_ context.Context, records [][]byte) error {
				if string(records[0]) != "first" {
					t.Fatal("out of order")
				}
				return outcome
			}
		})
		check(t, err, outcome)
	}
	check(t, q.Append(b), nil)
	for range 4 {
		check(t, q.ReplayOne(ctx, accept), nil)
	}
	check(t, q.ReplayOne(ctx, accept), ErrEmpty)
	if count, used := q.Usage(); count != 0 || used != 0 {
		t.Fatal(count, used)
	}
}

func TestSlowReplayDoesNotBlockAppend(t *testing.T) {
	dir := privateDir(t)
	q := open(t, dir, 4096)
	check(t, q.Append(batch()), nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, done := make(chan struct{}), make(chan error, 1)
	go func() {
		done <- q.ReplayOne(ctx, func(ID, ID) Deliver {
			return func(context.Context, [][]byte) error {
				close(started)
				<-ctx.Done()
				return nil
			}
		})
	}()
	<-started
	check(t, q.Close(), ErrBusy)
	check(t, q.ReplayOne(ctx, accept), ErrBusy)
	check(t, q.Append(batch()), nil)
	cancel()
	check(t, <-done, context.Canceled)
	check(t, q.Close(), nil)
	q = open(t, dir, 4096)
	for range 4 {
		check(t, q.ReplayOne(t.Context(), accept), nil)
	}
}

func TestSyncFailureStopsQueue(t *testing.T) {
	for _, point := range []string{"data", "publish", "checkpoint", "unlink"} {
		t.Run(point, func(t *testing.T) {
			dir := privateDir(t)
			q := open(t, dir, 4096)
			injected := errors.New("disk failure")
			if point == "checkpoint" || point == "unlink" {
				check(t, q.Append(batch()), nil)
				if point == "unlink" {
					check(t, q.ReplayOne(t.Context(), accept), nil)
				}
			}
			q.syncFile = func(f *os.File) error {
				if (f == q.dir) == (point != "data") {
					return injected
				}
				return f.Sync()
			}
			if point == "data" || point == "publish" {
				check(t, q.Append(batch()), injected)
			} else {
				check(t, q.ReplayOne(t.Context(), accept), injected)
			}
			check(t, q.Append(batch()), injected)
			check(t, q.ReplayOne(t.Context(), accept), injected)
			check(t, q.Close(), nil)
			q = open(t, dir, 4096)
			// No power loss here: an unsynced rename/unlink remains visible.
			switch point {
			case "publish":
				check(t, q.ReplayOne(t.Context(), accept), nil)
				check(t, q.ReplayOne(t.Context(), accept), nil)
			case "checkpoint":
				check(t, q.ReplayOne(t.Context(), accept), nil)
			}
			check(t, q.ReplayOne(t.Context(), accept), ErrEmpty)
			check(t, q.Append(batch()), nil)
		})
	}
}

func TestCrashRecovery(t *testing.T) {
	// Exit without Close or cleanup at three distinct persistence boundaries.
	if dir := os.Getenv("CATEGRAF_SPOOL_CHILD_DIR"); dir != "" {
		q := open(t, dir, 4096)
		point := os.Getenv("CATEGRAF_SPOOL_CHILD_POINT")
		if point == "staged" {
			q.syncFile = func(f *os.File) error {
				check(t, f.Sync(), nil)
				os.Exit(41)
				return nil
			}
		}
		check(t, q.Append(batch()), nil)
		if point == "partial" {
			check(t, q.ReplayOne(t.Context(), accept), nil)
		}
		os.Exit(42)
	}
	for _, point := range []string{"staged", "appended", "partial"} {
		t.Run(point, func(t *testing.T) {
			dir := privateDir(t)
			cmd := exec.Command(os.Args[0], "-test.run=^TestCrashRecovery$")
			cmd.Env = append(os.Environ(), "CATEGRAF_SPOOL_CHILD_DIR="+dir, "CATEGRAF_SPOOL_CHILD_POINT="+point)
			out, err := cmd.CombinedOutput()
			want := 42
			if point == "staged" {
				want = 41
			}
			if err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want {
				t.Fatalf("child: %v %s", err, out)
			}
			q := open(t, dir, 4096)
			var seen []byte
			for {
				err := q.ReplayOne(t.Context(), func(_ ID, target ID) Deliver {
					seen = append(seen, target[0])
					return accept(ID{}, ID{})
				})
				if errors.Is(err, ErrEmpty) {
					break
				}
				check(t, err, nil)
			}
			if !bytes.Equal(seen, map[string][]byte{"staged": nil, "appended": {1, 2}, "partial": {2}}[point]) {
				t.Fatal(seen)
			}
		})
	}
}

func TestCorruptionStopsRecovery(t *testing.T) {
	for _, mode := range []string{"truncated", "checksum", "name", "gap", "symlink", "foreign"} {
		t.Run(mode, func(t *testing.T) {
			dir := privateDir(t)
			q := open(t, dir, 4096)
			for range 3 {
				check(t, q.Append(batch()), nil)
			}
			path := filepath.Join(dir, q.entries[1].name)
			check(t, q.Close(), nil)
			switch mode {
			case "truncated":
				check(t, os.Truncate(path, 1), nil)
			case "checksum":
				data, err := os.ReadFile(path)
				check(t, err, nil)
				data[len(data)-1] ^= 1
				check(t, os.WriteFile(path, data, 0600), nil)
			case "name":
				check(t, os.Rename(path, path+".old"), nil)
			case "gap":
				check(t, os.Remove(path), nil)
			case "symlink":
				check(t, os.Symlink(path, filepath.Join(dir, staging)), nil)
			case "foreign":
				check(t, os.WriteFile(filepath.Join(dir, "other"), nil, 0600), nil)
			}
			_, err := Open(dir, 4096)
			check(t, err, ErrCorrupt)
			files, err := os.ReadDir(dir)
			check(t, err, nil)
			if len(files) < 2 {
				t.Fatal("discarded unrelated batches")
			}
		})
	}
}

func BenchmarkDurableRoundTrip(b *testing.B) {
	for _, count := range []int{1, 128, 1024} {
		b.Run(fmt.Sprintf("records%d", count), func(b *testing.B) {
			q := open(b, privateDir(b), MaxBatchBytes)
			group := batch()
			group.Records = make([][]byte, count)
			for i := range group.Records {
				group.Records[i] = bytes.Repeat([]byte("x"), 512)
			}
			b.SetBytes(int64(count * 512))
			b.ReportAllocs()
			for b.Loop() {
				if err := q.Append(group); err != nil {
					b.Fatal(err)
				}
				for range group.Targets {
					if err := q.ReplayOne(b.Context(), accept); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

func TestAllEightTargetsAndBudget(t *testing.T) {
	dir := privateDir(t)
	b := batch()
	b.Targets = []ID{{1}, {2}, {3}, {4}, {5}, {6}, {7}, {8}}
	n, err := b.size()
	check(t, err, nil)
	q := open(t, dir, int64(n-1))
	check(t, q.Append(b), ErrTooLarge)
	check(t, q.Close(), nil)
	q = open(t, dir, int64(n))
	check(t, q.Append(b), nil)
	for _, want := range b.Targets {
		check(t, q.Close(), nil)
		q = open(t, dir, int64(n))
		check(t, q.ReplayOne(t.Context(), func(_ ID, target ID) Deliver {
			if target != want {
				t.Fatalf("got target %d, want %d", target[0], want[0])
			}
			return accept(ID{}, ID{})
		}), nil)
	}
	check(t, q.ReplayOne(t.Context(), accept), ErrEmpty)
}

func TestCorruptHeadCannotDeliverOrAdvance(t *testing.T) {
	dir := privateDir(t)
	q := open(t, dir, 4096)
	check(t, q.Append(batch()), nil)
	path := filepath.Join(dir, q.entries[0].name)
	check(t, os.Truncate(path, 0), nil)
	check(t, q.ReplayOne(t.Context(), func(ID, ID) Deliver {
		t.Fatal("corrupt data reached authorization")
		return nil
	}), ErrCorrupt)
	check(t, q.Append(batch()), ErrCorrupt)
	if n, _ := q.Usage(); n != 1 {
		t.Fatal("released corrupt head")
	}
}

// BenchmarkRecovery isolates startup validation from the cost of publishing
// the backlog. The filesystem cache is warm, as on an ordinary agent reload.
func BenchmarkRecovery(b *testing.B) {
	for _, tc := range []struct{ batches, kib int }{
		{128, 64}, {128, 512}, {1024, 64}, {MaxBatches, 4},
	} {
		b.Run(fmt.Sprintf("%dx%dKiB", tc.batches, tc.kib), func(b *testing.B) {
			dir := privateDir(b)
			group := batch()
			group.Records = [][]byte{{0}}
			size, err := group.size()
			check(b, err, nil)
			group.Records[0] = make([]byte, tc.kib*1024-size+1)
			size, err = group.size()
			check(b, err, nil)
			data := group.encode(size)
			for i := range tc.batches {
				name := filename(uint64(i+1), 3, data)
				check(b, os.WriteFile(filepath.Join(dir, name), data, 0600), nil)
			}
			total := int64(tc.batches * size)
			b.SetBytes(total)
			b.ReportAllocs()
			for b.Loop() {
				q, err := Open(dir, total)
				if err != nil {
					b.Fatal(err)
				}
				if n, used := q.Usage(); n != tc.batches || used != total {
					b.Fatalf("recovered %d batches and %d bytes", n, used)
				}
				if err := q.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

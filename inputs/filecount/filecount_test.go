package filecount

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"flashcat.cloud/categraf/types"
)

func oldestTimestamp(t *testing.T, dir string) any {
	t.Helper()
	regularOnly := false
	ins := &Instance{Directories: []string{dir}, RegularOnly: &regularOnly}
	if err := ins.Init(); err != nil {
		t.Fatal(err)
	}
	slist := types.NewSampleList()
	ins.Gather(slist)
	for _, s := range slist.PopBackAll() {
		if s.Metric == "filecount_oldest_file_timestamp" && s.Labels["directory"] == dir {
			return s.Value
		}
	}
	t.Fatal("no filecount_oldest_file_timestamp")
	return nil
}

func setMtime(t *testing.T, path string, sec int64) {
	t.Helper()
	if err := os.Chtimes(path, time.Unix(sec, 0), time.Unix(sec, 0)); err != nil {
		t.Fatal(err)
	}
}

// The directory itself is counted before its empty content is merged, so this
// does not depend on the order of the walk.
func TestOldestTimestampWithEmptySubdirectory(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	setMtime(t, sub, 1700000000)

	if got, want := oldestTimestamp(t, dir), time.Unix(1700000000, 0).UnixNano(); got != want {
		t.Errorf("got %v, want %d", got, want)
	}
}

func TestOldestTimestampOfEpochFileInSubdirectory(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(sub, "file")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	setMtime(t, file, 0)
	setMtime(t, sub, 1700000000)

	if got := oldestTimestamp(t, dir); got != int64(0) {
		t.Errorf("got %v, want 0", got)
	}
}

func TestOldestTimestampOfEpochFileNextToAnother(t *testing.T) {
	dir := t.TempDir()
	files := []string{filepath.Join(dir, "a"), filepath.Join(dir, "b")}
	for _, file := range files {
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The walk is unsorted. Each file is the old one once, so one of the two
	// runs visits it first.
	for i, epoch := range files {
		setMtime(t, epoch, 0)
		setMtime(t, files[1-i], 1700000000)
		if got := oldestTimestamp(t, dir); got != int64(0) {
			t.Errorf("%s has mtime 0: got %v, want 0", filepath.Base(epoch), got)
		}
	}
}

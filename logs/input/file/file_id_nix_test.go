//go:build !no_logs && !windows

package file

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
)

func fileIDOfPath(t *testing.T, path string) string {
	t.Helper()
	f, err := openFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	return fileIDOf(f)
}

// The identity must be the inode alone: stable across renames and across
// device number changes (reboots, remounts), different for a recreated file.
func TestFileIDIsInodeOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	writeTestFile(t, path, []byte("line\n"))

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	want := strconv.FormatUint(uint64(info.Sys().(*syscall.Stat_t).Ino), 10)
	if got := fileIDOfPath(t, path); got != want {
		t.Fatalf("fileIDOf() = %q, want inode %q", got, want)
	}

	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	if got := fileIDOfPath(t, path+".1"); got != want {
		t.Fatalf("identity changed after rename: %q, want %q", got, want)
	}
	writeTestFile(t, path, []byte("line\n"))
	if got := fileIDOfPath(t, path); got == want {
		t.Fatalf("recreated file kept identity %q", got)
	}
}

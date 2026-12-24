package filecount

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"flashcat.cloud/categraf/types"
)

// A subdirectory without a matching file must not set the oldest timestamp to 0.
func TestOldestTimestampWithEmptySubdirectories(t *testing.T) {
	dir := t.TempDir()
	// The walk is unsorted, so use many empty directories: one of them is
	// visited after the file on every file system.
	for i := range 100 {
		if err := os.Mkdir(filepath.Join(dir, fmt.Sprintf("empty%d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
		if i == 50 {
			if err := os.WriteFile(filepath.Join(dir, "app.log"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	mtime := time.Unix(1700000000, 0)
	if err := os.Chtimes(filepath.Join(dir, "app.log"), mtime, mtime); err != nil {
		t.Fatal(err)
	}

	ins := &Instance{Directories: []string{dir}}
	if err := ins.Init(); err != nil {
		t.Fatal(err)
	}
	slist := types.NewSampleList()
	ins.Gather(slist)

	got := map[string]string{}
	for _, s := range slist.PopBackAll() {
		if s.Labels["directory"] == dir {
			got[s.Metric] = fmt.Sprint(s.Value)
		}
	}
	for metric, want := range map[string]string{
		"filecount_count":                 "1",
		"filecount_oldest_file_timestamp": fmt.Sprint(mtime.UnixNano()),
		"filecount_newest_file_timestamp": fmt.Sprint(mtime.UnixNano()),
	} {
		if got[metric] != want {
			t.Errorf("%s: got %s, want %s", metric, got[metric], want)
		}
	}
}

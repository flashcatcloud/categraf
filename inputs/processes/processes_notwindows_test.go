//go:build !windows

package processes

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGatherFromProcCommandNames(t *testing.T) {
	proc := t.TempDir()
	t.Setenv("HOST_PROC", proc)
	const rest = " 1 1 1 0 -1 4194560 1 1 1 1 1 1 1 1 20 0 3 0 100"
	for pid, stat := range map[string]string{
		"1": "1 (init) S" + rest,
		"2": "2 (a) R (b)) D" + rest, // the command name may contain parentheses
		"3": "3 truncated",           // no closing parenthesis: skipped
	} {
		dir := filepath.Join(proc, pid)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0600); err != nil {
			t.Fatal(err)
		}
	}
	fields := getEmptyFields()
	if err := (&Processes{}).gatherFromProc(fields); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]int64{"total": 2, "sleeping": 1, "blocked": 1, "running": 0, "total_threads": 6} {
		if got := fields[name]; got != want {
			t.Errorf("%s = %v, want %d", name, got, want)
		}
	}
}

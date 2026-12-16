//go:build !no_logs && !windows

package file

import (
	"fmt"
	"os"
	"syscall"
)

// fileIDOf returns an identity for the open file that survives renames and
// differs for a file recreated at the same path: device and inode. It returns
// an empty string when the identity is unavailable.
func fileIDOf(f *os.File) string {
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d:%d", uint64(st.Dev), uint64(st.Ino))
}

//go:build !no_logs && !windows

package file

import (
	"os"
	"strconv"
	"syscall"
)

// fileIDOf returns an identity for the open file that survives renames and
// differs for a file recreated at the same path: its inode number. It returns
// an empty string when the identity is unavailable.
//
// The device number is left out on purpose: it is not stable across reboots
// or remounts for device-mapper/LVM volumes, NFS and btrfs subvolumes, and a
// changed device would make every tailed file look replaced and be read again
// from the start. The identity is only compared for the same path, where a
// recreated file gets a new inode; the size check still applies.
func fileIDOf(f *os.File) string {
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return strconv.FormatUint(uint64(st.Ino), 10)
}

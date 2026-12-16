//go:build !no_logs && windows

package file

import (
	"fmt"
	"os"
	"syscall"
)

// fileIDOf returns an identity for the open file that survives renames and
// differs for a file recreated at the same path: volume serial number and file
// index, the same values os.SameFile compares. It returns an empty string when
// the identity is unavailable.
func fileIDOf(f *os.File) string {
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &info); err != nil {
		return ""
	}
	return fmt.Sprintf("%x:%x:%x", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow)
}

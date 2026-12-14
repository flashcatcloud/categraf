//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package persistqueue

import (
	"fmt"
	"os"
)

// LockSupported reports whether a queue directory is locked against a second
// process.
const LockSupported = false

// lockDir only keeps the lock file open on platforms without flock; running
// two processes on the same queue directory is not detected there.
func lockDir(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	return f, nil
}

func unlockDir(f *os.File) {
	if f != nil {
		_ = f.Close()
	}
}

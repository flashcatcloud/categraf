//go:build !no_logs && (linux || darwin)

package spool

import (
	"os"
	"syscall"
)

func lock(dir *os.File) error {
	return lockFD(int(dir.Fd()), syscall.Flock)
}

func lockFD(fd int, flock func(int, int) error) error {
	for {
		err := flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		switch err {
		case syscall.EINTR:
			continue
		case syscall.EWOULDBLOCK:
			return ErrBusy
		default:
			return err
		}
	}
}

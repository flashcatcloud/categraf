//go:build !no_logs && !linux && !darwin

package spool

import (
	"errors"
	"os"
)

func lock(*os.File) error {
	return errors.ErrUnsupported
}

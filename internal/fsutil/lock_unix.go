//go:build !windows

package fsutil

import (
	"errors"
	"os"
	"syscall"
)

func lockWhole(file *os.File) error {
	err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return ErrLockHeld
	}
	return err
}

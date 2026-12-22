//go:build !windows

package session

import (
	"os"
	"path/filepath"
	"syscall"

	"github.com/discordwell/subrouter/internal/fsutil"
)

type storeFileLock struct {
	file *os.File
}

func lockSessionStore(path string) (*storeFileLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	file, err := fsutil.OpenLock(path + ".lock")
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		_ = file.Close()
		return nil, err
	}
	return &storeFileLock{file: file}, nil
}

func (l *storeFileLock) Close() error {
	unlockErr := syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	closeErr := l.file.Close()
	if unlockErr != nil {
		return unlockErr
	}
	return closeErr
}

package fsutil

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Lock is a lock file held against every other process of this machine and
// every other goroutine of this one, unless it is shared. The file stays when it is given back: one
// that is deleted lets the next caller lock another file of the same name.
type Lock struct {
	file *os.File
	turn chan struct{} // nil for a shared one
}

var ErrLockHeld = errors.New("the lock is held")

// turns has one place for each lock file, so of the goroutines of this process
// that wait for it only one has the file open.
var turns sync.Map

func turnFor(path string) chan struct{} {
	turn, _ := turns.LoadOrStore(filepath.Clean(path), make(chan struct{}, 1))
	return turn.(chan struct{})
}

// LockFile waits for the lock at path until ctx ends.
func LockFile(ctx context.Context, path string) (*Lock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	turn := turnFor(path)
	select {
	case turn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return lockInTurn(path, turn, func() error { return aMoment(ctx) })
}

// ShareLockFile waits for a lock that others may share, and that LockFile and TryLockFile may not.
func ShareLockFile(ctx context.Context, path string) (*Lock, error) {
	return lockInTurn(path, nil, func() error { return aMoment(ctx) })
}

func aMoment(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(10 * time.Millisecond):
		return nil
	}
}

// TryLockFile is LockFile for a caller that does not wait: ErrLockHeld.
func TryLockFile(path string) (*Lock, error) {
	turn := turnFor(path)
	select {
	case turn <- struct{}{}:
	default:
		return nil, ErrLockHeld
	}
	return lockInTurn(path, turn, func() error { return ErrLockHeld })
}

// lockInTurn asks wait whether to try again each time another has it.
func lockInTurn(path string, turn chan struct{}, wait func() error) (*Lock, error) {
	var file *os.File
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err == nil {
		file, err = OpenLock(path)
	}
	for err == nil {
		if err = lockWhole(file, turn == nil); err == nil {
			return &Lock{file: file, turn: turn}, nil
		}
		if errors.Is(err, ErrLockHeld) {
			err = wait()
		}
	}
	if file != nil {
		_ = file.Close()
	}
	if turn != nil {
		<-turn
	}
	return nil, err
}

// Close gives the lock back. The system does so when the file is closed.
func (l *Lock) Close() error {
	err := l.file.Close()
	if l.turn != nil {
		<-l.turn
	}
	return err
}

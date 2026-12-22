package fsutil

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

// ReplaceFile atomically replaces path with body: it writes a uniquely named
// temporary sibling, fsyncs it, and renames it over path. It does not sync
// the parent directory; callers that need the rename itself to survive power
// loss follow it with SyncDir (or use WriteFileAtomic).
func ReplaceFile(path string, body []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tempPath := file.Name()
	defer func() { _ = os.Remove(tempPath) }()
	if err := file.Chmod(mode); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(body); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(tempPath, path)
}

// SyncDir fsyncs a directory so renames and creations inside it are durable.
// Windows cannot fsync a directory handle and persists renames with the
// metadata journal, so it is a no-op there.
func SyncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := directory.Sync(); err != nil {
		_ = directory.Close()
		return err
	}
	return directory.Close()
}

// WriteFileAtomic durably replaces path with body so a crash leaves either the
// previous contents or the new contents, never a truncated file.
func WriteFileAtomic(path string, body []byte, mode os.FileMode) error {
	if err := ReplaceFile(path, body, mode); err != nil {
		return err
	}
	return SyncDir(filepath.Dir(path))
}

// ErrNoRoom is HoldRoom's error.
var ErrNoRoom = errors.New("the login was not renewed, because the new one could not be saved")

// HoldRoom shows that the login file at path can be replaced, and keeps the
// room that takes until release is called. A refresh token is spent only while
// its successor's place is held: the provider gives each out once.
func HoldRoom(path string) (release func(), err error) {
	held := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".room")
	release = func() { _ = os.Remove(held) }
	room := make([]byte, 64<<10)
	_, _ = rand.Read(room) // some file systems store zeros in no room at all
	err = os.MkdirAll(filepath.Dir(path), 0o700)
	var file *os.File
	if err == nil {
		file, err = os.OpenFile(held, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	}
	if err == nil {
		if _, err = file.Write(room); err == nil {
			err = file.Sync()
		}
		if err = errors.Join(err, file.Close()); err != nil {
			release()
		}
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err // a path may hold digits that read as a status
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNoRoom, err)
	}
	return release, nil
}

// SetAside renames a file that cannot be read, so that another can take its
// place and a person can still rescue it.
func SetAside(path string) (aside string, err error) {
	aside = fmt.Sprintf("%s.corrupt-%d", path, time.Now().UnixNano())
	return aside, os.Rename(path, aside)
}

// Refused reports a file that is there and cannot be read whoever asks again:
// this user has no right to it, or it is a folder.
func Refused(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EISDIR)
}

// OpenLock opens the lock file at path. One that this user cannot open is
// made anew: a lock file holds nothing that could be lost.
func OpenLock(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if Refused(err) && os.Remove(path) == nil {
		return os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	}
	return file, err
}

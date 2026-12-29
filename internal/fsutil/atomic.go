package fsutil

import (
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
// loss follow it with SyncDir (or use WriteFileAtomic). Written by root, the
// file belongs to the folder's owner, whose daemon has to read it.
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
	if err := MatchDirOwner(file, dir); err != nil {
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

// MakeDir makes a folder for logins. One that root makes belongs to the owner
// of the folder that it lies in, whose daemon has to read it.
func MakeDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	folder, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(MatchDirOwner(folder, filepath.Dir(dir)), folder.Close())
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

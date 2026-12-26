//go:build !windows

package fsutil

import (
	"os"
	"syscall"
	"testing"
)

var (
	euid  = os.Geteuid
	chown = func(file *os.File, uid, gid int) error { return file.Chown(uid, gid) }
)

// MatchDirOwner gives file the owner of dir when this process is root and the
// two differ: on a box an operator runs a command as root, and the daemon's
// user has to read what it wrote. Anyone else cannot chown, and writes as
// themselves.
func MatchDirOwner(file *os.File, dir string) error {
	if euid() != 0 {
		return nil
	}
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid == 0 {
		return nil
	}
	return chown(file, int(stat.Uid), int(stat.Gid))
}

// ActAsRootForTest has MatchDirOwner take this process for root and tell given
// what it would hand to whom. A test cannot run as root.
func ActAsRootForTest(t testing.TB, given func(name string, uid int)) {
	oldEUID, oldChown := euid, chown
	t.Cleanup(func() { euid, chown = oldEUID, oldChown })
	euid = func() int { return 0 }
	chown = func(file *os.File, uid, _ int) error {
		given(file.Name(), uid)
		return nil
	}
}

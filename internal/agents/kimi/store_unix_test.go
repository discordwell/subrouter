//go:build !windows

package kimi

import (
	"os"
	"path/filepath"
	"testing"
)

// An account whose login is a link to a file elsewhere is removed by its link, also when the file has long gone. The file, which
// is not ours, stays.
func TestRemovingALinkedLoginLeavesWhatItLeadsTo(t *testing.T) {
	theirs := filepath.Join(t.TempDir(), "theirs.json")
	if err := os.WriteFile(theirs, []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{theirs, theirs + ".gone"} {
		store := Store{Path: filepath.Join(t.TempDir(), "unused-cli.json"), ManagedDir: t.TempDir()}
		name, err := managedFilename("kimi-subscription:linked")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(store.ManagedDir, name)); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := store.RemoveManagedAccount("linked"); err != nil || !ok {
			t.Errorf("%s: removed %v (%v)", target, ok, err)
		}
		if left, err := os.ReadDir(store.ManagedDir); err != nil || len(left) != 0 {
			t.Errorf("%s: left %v (%v)", target, left, err)
		}
	}
	if body, err := os.ReadFile(theirs); string(body) != "theirs" {
		t.Errorf("their file holds %q (%v)", body, err)
	}
}

package fsutil

import (
	"os"
	"path/filepath"
	"testing"
)

// A login or a list of chats is replaced as a whole, with its new rights also over a file that everybody could
// read. Whether that works or not, no copy of a login stays beside it.
func TestAReplacedFileHasItsRightsAndNoCopyBesideIt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "login")
	if err := os.WriteFile(path, []byte("old, and longer than the new one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(path, []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(path)
	info, err := os.Stat(path)
	if err != nil || string(body) != "new\n" || info.Mode().Perm() != 0o600 {
		t.Fatalf("it holds %q with %v: %v", body, info, err)
	}
	// Renaming a file over a folder that is not empty fails on every system.
	if err := os.MkdirAll(filepath.Join(dir, "blocked", "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	err = ReplaceFile(filepath.Join(dir, "blocked"), []byte("new\n"), 0o600)
	if entries, _ := os.ReadDir(dir); err == nil || len(entries) != 2 {
		t.Fatalf("after %v the folder holds %v, want login and blocked", err, entries)
	}
}

// Each system has its own call for this (rename_noreplace_*.go), and a plain rename takes the place of an empty
// folder without a word. A removal of a Qwen account that is undone must not take that of a new sign-in.
func TestRenameNoReplaceLeavesAnEmptyFolderAlone(t *testing.T) {
	root := t.TempDir()
	source, taken := filepath.Join(root, "source"), filepath.Join(root, "taken")
	for _, dir := range []string{filepath.Join(source, "login"), taken} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	err := RenameNoReplace(source, taken)
	if _, there := os.Stat(filepath.Join(source, "login")); err == nil || there != nil {
		t.Fatalf("the folder was replaced: %v, %v", err, there)
	}
}

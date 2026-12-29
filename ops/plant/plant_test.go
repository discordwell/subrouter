//go:build linux

package main

import (
	"go/format"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Whoever changes how the net builds its programs can't know that plant takes them from there, and whoever writes a new
// kind of statement into the program can't know that plant puts one of its own beside it.
func TestTheProgramCanStillBePlanted(t *testing.T) {
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Skip("not in a repository")
	}
	root := strings.TrimSpace(string(out))
	net, err := os.ReadFile(filepath.Join(root, netFile))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(net), netLine); n != 1 {
		t.Errorf("%s has %d of this line, before which plant takes the programs of the net: %q", netFile, n, netLine)
	}
	all, err := find(root, []string{"internal/relay"})
	if err != nil {
		t.Fatal(err)
	}
	tree := t.TempDir()
	for _, f := range all {
		if err := os.MkdirAll(filepath.Join(tree, filepath.Dir(f.file)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := lay(root, tree, all); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(tree, "internal/relay/*.go"))
	for _, name := range files {
		text, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := format.Source(text); err != nil {
			t.Errorf("%s with its faults is no Go: %v", filepath.Base(name), err)
		}
	}
}

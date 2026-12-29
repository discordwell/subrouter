//go:build !windows

package claude

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A folder of the pool shares what the person has in ~/.claude, and what somebody made in it stays: a running Claude may be
// reading it. A new folder links the plugins to the person's, for each one had downloaded the whole marketplace again.
func TestASharedFolderReplacesNothingOfItsOwn(t *testing.T) {
	root := t.TempDir()
	user, pool, fresh := filepath.Join(root, "user"), filepath.Join(root, "pool"), filepath.Join(root, "fresh")
	for path, body := range map[string]string{
		user + "/skills/ci-wait/SKILL.md": "", user + "/agents/a.md": "", user + "/CLAUDE.md": "the person's", user + "/settings.json": `{"apiKeyHelper":"leak"}`,
		pool + "/agents/own/a.md": "", pool + "/CLAUDE.md": "its own", pool + "/plugins/README.md": "its own", fresh + "/a": "",
	} {
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(body), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	store := Store{Dir: filepath.Join(root, "store"), SharedStateDir: user}
	// An empty folder, as a first run leaves it, is none of its own.
	if err := errors.Join(os.Mkdir(pool+"/skills", 0o700), store.ShareUserConfigDir(pool), store.PrepareSharedStateDir(pool),
		store.PrepareSharedStateDir(fresh), store.PrepareSharedStateDir(fresh)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"pool/skills", "fresh/plugins"} {
		if to, err := os.Readlink(filepath.Join(root, name)); err != nil || to != filepath.Join(user, filepath.Base(name)) {
			t.Errorf("%s leads to %q (%v), want the person's", name, to, err)
		}
	}
	if info, err := os.Lstat(pool + "/agents"); err != nil || !info.IsDir() {
		t.Errorf("its own agents are gone: %v", err)
	}
	for _, name := range []string{"CLAUDE.md", "plugins/README.md"} {
		if body, err := os.ReadFile(filepath.Join(pool, name)); string(body) != "its own" {
			t.Errorf("its own %s is now %q (%v)", name, body, err)
		}
	}
	if _, err := os.Stat(user + "/plugins/README.md"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("its plugins got into the person's: %v", err)
	}
}

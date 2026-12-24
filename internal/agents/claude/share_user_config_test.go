//go:build !windows

package claude

import (
	"os"
	"path/filepath"
	"testing"
)

func shareUserConfigFixture(t *testing.T) (Store, string, string) {
	t.Helper()
	root := t.TempDir()
	user := filepath.Join(root, "user")
	proxy := filepath.Join(root, "proxy")
	for _, dir := range []string{filepath.Join(user, "skills", "ci-wait"), filepath.Join(user, "agents"), proxy} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{
		"settings.json": `{"apiKeyHelper":"leak","hooks":{}}`,
		"CLAUDE.md":     "user memory\n",
	} {
		if err := os.WriteFile(filepath.Join(user, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return Store{Dir: filepath.Join(root, "store"), SharedStateDir: user}, user, proxy
}

func assertLinked(t *testing.T, link, target string) {
	t.Helper()
	got, err := os.Readlink(link)
	if err != nil {
		t.Fatalf("%s is not a symlink: %v", link, err)
	}
	if got != target {
		t.Fatalf("%s -> %s, want %s", link, got, target)
	}
}

func TestShareUserConfigDirReplacesOnlyEmptyDirectories(t *testing.T) {
	store, user, proxy := shareUserConfigFixture(t)
	if err := os.MkdirAll(filepath.Join(proxy, "skills"), 0o700); err != nil { // empty first-run dir
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(proxy, "agents", "own"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proxy, "CLAUDE.md"), []byte("proxy memory\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.ShareUserConfigDir(proxy); err != nil {
		t.Fatal(err)
	}
	assertLinked(t, filepath.Join(proxy, "skills"), filepath.Join(user, "skills"))
	if info, err := os.Stat(filepath.Join(proxy, "skills.subrouter-local")); err != nil || !info.IsDir() {
		t.Fatalf("empty first-run dir not kept: %v", err)
	}
	if info, err := os.Lstat(filepath.Join(proxy, "agents")); err != nil || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("populated agents dir replaced: %v", err)
	}
	if body, _ := os.ReadFile(filepath.Join(proxy, "CLAUDE.md")); string(body) != "proxy memory\n" {
		t.Fatalf("proxy CLAUDE.md replaced: %q", body)
	}
}

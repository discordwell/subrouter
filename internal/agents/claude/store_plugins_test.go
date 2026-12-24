package claude

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Every new profile or proxy directory downloaded Claude's plugin marketplace
// again (upstream #435). A new directory links plugins/ to the user's; an
// existing one is never touched, because a running Claude may be reading it
// and two marketplace checkouts cannot be merged file by file.
func TestPrepareSharedStateDirLinksPluginsOnlyWhenAbsent(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "shared")
	store := Store{Dir: filepath.Join(root, "store"), SharedStateDir: shared}
	fresh, existing := filepath.Join(root, "fresh"), filepath.Join(root, "existing")
	own := filepath.Join(existing, "plugins", "README.md")
	if err := errors.Join(os.MkdirAll(fresh, 0o700), os.MkdirAll(filepath.Dir(own), 0o700), os.WriteFile(own, []byte("profile copy"), 0o600)); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{fresh, existing, fresh} {
		if err := store.PrepareSharedStateDir(dir); err != nil {
			t.Fatal(err)
		}
	}
	if link, err := os.Readlink(filepath.Join(fresh, "plugins")); err != nil || link != filepath.Join(shared, "plugins") {
		t.Fatalf("a new profile's plugins link to %q (%v), want the shared ones", link, err)
	}
	if info, err := os.Lstat(filepath.Dir(own)); err != nil || !info.IsDir() {
		t.Fatalf("existing plugins are no longer a directory of their own: %v", err)
	}
	if body, err := os.ReadFile(own); err != nil || string(body) != "profile copy" {
		t.Fatalf("existing plugins changed: %q %v", body, err)
	}
	if _, err := os.Stat(filepath.Join(shared, "plugins", "README.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("existing plugins were merged into shared state: %v", err)
	}
}

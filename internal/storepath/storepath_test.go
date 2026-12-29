package storepath

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// put writes files as somebody left them before this start.
func put(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, name := range names {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func there(path ...string) bool {
	_, err := os.Stat(filepath.Join(path...))
	return err == nil
}

// Whoever comes from the program before this one finds the accounts of ~/.codex-accounts here, once: an account
// that is removed afterwards stays removed, though the old folder still has it. That holds too where the folder was
// there already, empty or with accounts of a build that kept no note of what it had taken over.
func TestTheOldFoldersAccountsComeOnceAndStayRemoved(t *testing.T) {
	const ann, bob = "accounts/ann@example.com.json", "accounts/bob@example.com.json"
	for name, before := range map[string]func(t *testing.T, target string){
		"a new machine":      func(*testing.T, string) {},
		"an empty folder":    func(t *testing.T, target string) { _ = os.MkdirAll(target, 0o700) },
		"a build without it": func(t *testing.T, target string) { put(t, target, bob) },
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv(stateDirEnv, "")
			old, target := filepath.Join(home, ".codex-accounts"), filepath.Join(home, ".subrouter", "codex")
			put(t, old, ann, ".ann@example.com.json.lock")
			before(t, target)
			had := there(target, bob)
			if CodexDir() != target || there(target, ann) == had || there(target, ".ann@example.com.json.lock") || !there(old, ann) {
				t.Fatal("the accounts did not come, or came over others, or came with a lock, or are gone from the old folder")
			}
			if err := os.RemoveAll(filepath.Join(target, "accounts")); err != nil {
				t.Fatal(err)
			}
			if CodexDir(); there(target, ann) {
				t.Error("a removed account is back")
			}
			if dir := CodexDirForReadOnlyInspection(); dir != target {
				t.Error("a command that only looks reads the removed account in", dir)
			}
		})
	}
}

// A daemon and a command start together on a new machine. One of them is a moment later, and not each time at the same step.
func TestTwoFirstStartsAtOnceBothFindTheAccounts(t *testing.T) {
	for range 30 {
		root := t.TempDir()
		old, target := filepath.Join(root, "old"), filepath.Join(root, "state", "codex")
		names := []string{"accounts/a.json", "accounts/b.json", "accounts/c.json"}
		put(t, old, names...)
		var both sync.WaitGroup
		start := make(chan bool)
		for range 2 {
			both.Go(func() {
				<-start
				if err := MigrateCodexDir(target, old); err != nil {
					t.Error(err)
				}
				for _, name := range names {
					if !there(target, name) {
						t.Error(name, "is not there")
					}
				}
			})
		}
		close(start)
		both.Wait()
	}
}

package claude

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLocalProfilesShareClaudeHistoryWithoutLosingExistingFiles(t *testing.T) {
	root := t.TempDir()
	store := Store{
		Dir:            filepath.Join(root, "subrouter"),
		SharedStateDir: filepath.Join(root, ".claude"),
	}
	first, err := store.CreateProfile("work")
	if err != nil {
		t.Fatal(err)
	}
	projects := filepath.Join(first, "projects")
	info, err := os.Lstat(projects)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s is not a symlink", projects)
	}
	if err := os.WriteFile(filepath.Join(projects, "session.jsonl"), []byte("shared"), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := store.CreateProfile("personal")
	if err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(filepath.Join(second, "projects", "session.jsonl")); err != nil || string(body) != "shared" {
		t.Fatalf("second profile did not share history: %q, %v", body, err)
	}
}

// chatFiles writes the files of a folder, and readChatFiles reads them all.
func chatFiles(t *testing.T, folder string, files map[string]string) {
	t.Helper()
	for name, words := range files {
		path := filepath.Join(folder, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(words), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
}

func readChatFiles(t *testing.T, folder string) map[string]string {
	t.Helper()
	files := map[string]string{}
	if err := filepath.WalkDir(folder, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		name, _ := filepath.Rel(folder, path)
		body, err := os.ReadFile(path)
		files[name] = string(body)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

// No chat is written over and none is moved twice, also after a move that was
// stopped once it had linked a file.
func TestExistingProfileHistoryMigratesAndPreservesConflicts(t *testing.T) {
	root := t.TempDir()
	instance, shared := filepath.Join(root, "profile"), filepath.Join(root, ".claude")
	chatFiles(t, instance, map[string]string{
		"projects/same.jsonl": "profile", "projects/folder/a.jsonl": "profile", "projects/both/mine.jsonl": "profile",
		"projects/both/linked.jsonl": "linked", "sessions/1.key": "profile",
	})
	chatFiles(t, shared, map[string]string{"projects/same.jsonl": "shared", "projects/folder": "shared", "projects/both/theirs.jsonl": "shared", "sessions/1.key": "shared"})
	if err := os.Link(filepath.Join(instance, "projects/both/linked.jsonl"), filepath.Join(shared, "projects/both/linked.jsonl")); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"projects/same.jsonl": "shared", "projects/same.jsonl.subrouter-legacy-1": "profile",
		"projects/folder": "shared", "projects/folder.subrouter-legacy-1/a.jsonl": "profile",
		"projects/both/theirs.jsonl": "shared", "projects/both/mine.jsonl": "profile", "projects/both/linked.jsonl": "linked",
		"sessions/1.key": "shared", "sessions/1.key.subrouter-legacy-1": "profile",
	}
	for launch := range 2 {
		if err := (Store{Dir: root, SharedStateDir: shared}).PrepareSharedStateDir(instance); err != nil {
			t.Fatal(err)
		}
		got := readChatFiles(t, shared)
		maps.DeleteFunc(got, func(name, _ string) bool { return strings.HasSuffix(name, ".lock") })
		if !maps.Equal(got, want) {
			t.Fatalf("launch %d: %v, want %v", launch, got, want)
		}
		if through := readChatFiles(t, filepath.Join(instance, "projects")+"/."); len(through) != 7 {
			t.Fatalf("launch %d: the profile sees %v", launch, through)
		}
	}
	if info, err := os.Stat(filepath.Join(shared, "sessions/1.key.subrouter-legacy-1")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the moved key: %v, %v; want it for its owner alone", info, err)
	}
}

// Many launches at once, of two profiles whose chats have the same names.
func TestConcurrentSharedStatePreparationIsIdempotent(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, ".claude")
	store := Store{Dir: root, SharedStateDir: shared}
	want := map[string]int{}
	for _, profile := range []string{"work", "play"} {
		files := map[string]string{}
		for index := range 32 {
			name := fmt.Sprintf("projects/chat-%d.jsonl", index)
			files[name] = profile + " " + name
			want[files[name]]++
		}
		chatFiles(t, filepath.Join(root, profile), files)
	}
	start, failed := make(chan struct{}), make(chan error, 32)
	for launch := range cap(failed) {
		go func() {
			<-start
			failed <- store.PrepareSharedStateDir(filepath.Join(root, []string{"work", "play"}[launch%2]))
		}()
	}
	close(start)
	for range cap(failed) {
		if err := <-failed; err != nil {
			t.Fatal(err)
		}
	}
	got := map[string]int{}
	for _, words := range readChatFiles(t, filepath.Join(shared, "projects")) {
		got[words]++
	}
	if !maps.Equal(got, want) {
		t.Fatalf("%d chats of %d are there once", len(got), len(want))
	}
}

// A Claude Code that has a chat open writes on into it after the move, also where
// its name was taken by a chat with the same words so far.
func TestAnOpenChatGoesOnAfterItsFolderMoved(t *testing.T) {
	for _, taken := range []bool{false, true} {
		root := t.TempDir()
		shared, instance := filepath.Join(root, ".claude"), filepath.Join(root, "profile")
		want := map[string]string{"chat.jsonl": "before after"}
		if taken {
			chatFiles(t, shared, map[string]string{"projects/chat.jsonl": "before "})
			want = map[string]string{"chat.jsonl": "before ", "chat.jsonl.subrouter-legacy-1": "before after"}
		}
		chatFiles(t, instance, map[string]string{"projects/chat.jsonl": "before "})
		chat, err := os.OpenFile(filepath.Join(instance, "projects/chat.jsonl"), os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer chat.Close()
		if err := (Store{Dir: root, SharedStateDir: shared}).PrepareSharedStateDir(instance); err != nil {
			t.Fatal(err)
		}
		if _, err := chat.WriteString("after"); err != nil {
			t.Fatal(err)
		}
		if got := readChatFiles(t, filepath.Join(shared, "projects")); !maps.Equal(got, want) {
			t.Errorf("a name that is taken %v: %q, want %q", taken, got, want)
		}
	}
}

// A Claude Code that is running begins chats while a launch moves its folder.
// Those that came late were deleted with the folder (found 2026-12-29).
func TestAChatBegunWhileItsFolderMovesIsKept(t *testing.T) {
	for round := range 3 {
		root := t.TempDir()
		shared, instance := filepath.Join(root, ".claude"), filepath.Join(root, "profile")
		old := map[string]string{}
		for index := range 300 { // so many that others come while these move
			old[fmt.Sprintf("projects/-old/chat-%d.jsonl", index)] = "old"
		}
		chatFiles(t, instance, old)
		stop, begun := make(chan struct{}), make(chan []string)
		go func() {
			var names []string
			for index := 0; ; index++ {
				select {
				case <-stop:
					begun <- names
					return
				case <-time.After(100 * time.Microsecond):
				}
				name := fmt.Sprintf("projects/-new-%d/chat.jsonl", index)
				if index%2 == 0 {
					name = fmt.Sprintf("projects/-old/late-%d.jsonl", index)
				}
				path := filepath.Join(instance, name)
				if os.MkdirAll(filepath.Dir(path), 0o700) == nil && os.WriteFile(path, []byte("new"), 0o600) == nil {
					names = append(names, name)
				}
			}
		}()
		moveErr := (Store{Dir: root, SharedStateDir: shared}).PrepareSharedStateDir(instance)
		close(stop)
		for _, name := range append(<-begun, slices.Collect(maps.Keys(old))...) {
			_, here := os.Stat(filepath.Join(instance, name))
			_, there := os.Stat(filepath.Join(shared, name))
			if here != nil && there != nil {
				t.Fatalf("round %d: %s is in neither folder (the move said %v)", round, name, moveErr)
			}
		}
	}
}

// A profile whose folder is a link to ~/.claude has the shared chats already, and
// moving them onto themselves would delete them.
func TestAProfileFolderThatIsTheSharedOneKeepsItsChats(t *testing.T) {
	root := t.TempDir()
	shared, instance := filepath.Join(root, ".claude"), filepath.Join(root, "profile")
	chats := map[string]string{"-work/chat.jsonl": "chat"}
	chatFiles(t, filepath.Join(shared, "projects"), chats)
	if err := os.Symlink(shared, instance); err != nil {
		t.Fatal(err)
	}
	if err := (Store{Dir: root, SharedStateDir: shared}).PrepareSharedStateDir(instance); err != nil {
		t.Fatal(err)
	}
	if got := readChatFiles(t, filepath.Join(shared, "projects")); !maps.Equal(got, chats) {
		t.Fatalf("%v is left of %v", got, chats)
	}
}

func TestSharedHistorySupportsExistingExternalDirectorySymlink(t *testing.T) {
	root := t.TempDir()
	instance := filepath.Join(root, "profile")
	shared := filepath.Join(root, ".claude")
	legacy := filepath.Join(root, "legacy-projects")
	for _, path := range []string{filepath.Join(instance, "projects"), shared, legacy} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(legacy, filepath.Join(shared, "projects")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "old.jsonl"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(instance, "projects", "new.jsonl"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := Store{Dir: root, SharedStateDir: shared}
	for i := 0; i < 2; i++ {
		if err := store.PrepareSharedStateDir(instance); err != nil {
			t.Fatalf("launch %d: %v", i, err)
		}
	}
	for name, want := range map[string]string{"old.jsonl": "old", "new.jsonl": "new"} {
		body, err := os.ReadFile(filepath.Join(instance, "projects", name))
		if err != nil || string(body) != want {
			t.Fatalf("history %s = %q, %v", name, body, err)
		}
	}
	if got, err := os.Readlink(filepath.Join(shared, "projects")); err != nil || got != legacy {
		t.Fatalf("shared link changed: %q, %v", got, err)
	}
}

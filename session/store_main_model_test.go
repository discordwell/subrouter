package session

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A session's main model (PATCHES §114) is written to the file, so another
// process and the next one read it; a session with no assignment gets a record
// that names no account; every placement keeps it; and writing the model
// already recorded leaves the file alone.
func TestMainModelIsPersistedAndKeptByEveryPlacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	store, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	reopened := func(what string) Assignment {
		t.Helper()
		next, err := NewStore(path)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := next.Get("claude", "s1")
		if !ok {
			t.Fatalf("%s: no record", what)
		}
		return got
	}

	previous, err := store.NoteMainModel("claude", "s1", "claude-fable")
	if err != nil || previous != "" {
		t.Fatalf("first main model: previous %q, err %v; want none recorded", previous, err)
	}
	if got := reopened("a session with no assignment"); got.MainModel != "claude-fable" || got.AccountID != "" || got.CreatedAt.IsZero() {
		t.Fatalf("record %+v; want main model claude-fable, no account, a creation time", got)
	}

	if _, err := store.Put("claude", "s1", "owner", ""); err != nil {
		t.Fatal(err)
	}
	if got := reopened("the first placement"); got.MainModel != "claude-fable" || got.AccountID != "owner" {
		t.Fatalf("after the first placement: %+v; want owner, main model kept", got)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	unchanged := info.ModTime().Add(-time.Hour)
	if err := os.Chtimes(path, unchanged, unchanged); err != nil {
		t.Fatal(err)
	}
	if previous, err := store.NoteMainModel("claude", "s1", "claude-fable"); err != nil || previous != "claude-fable" {
		t.Fatalf("same main model again: previous %q, err %v", previous, err)
	}
	if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(unchanged) {
		t.Fatalf("the model already recorded rewrote the file (%v)", err)
	}

	if previous, err := store.NoteMainModel("claude", "s1", "claude-opus"); err != nil || previous != "claude-fable" {
		t.Fatalf("a new main model: previous %q, err %v; want claude-fable", previous, err)
	}
	all := func(Assignment) bool { return true }
	for _, write := range []struct {
		name string
		do   func() error
	}{
		{"Put on another account", func() error { _, err := store.Put("claude", "s1", "other", ""); return err }},
		{"CompareAndPut", func() error { _, _, err := store.CompareAndPut("claude", "s1", "other", "owner", ""); return err }},
		{"PutRefugee", func() error {
			_, _, err := store.PutRefugee("claude", "s1", "third", Refugee{Origin: "box-a/acct-a", PlacedAt: time.Now()}, 4, all)
			return err
		}},
		{"Wait", func() error {
			return store.Wait("claude", "s1", Waiting{Peer: "box-a", Account: "acct-a", Since: time.Now()})
		}},
	} {
		if err := write.do(); err != nil {
			t.Fatal(err)
		}
		if got := reopened(write.name); got.MainModel != "claude-opus" {
			t.Fatalf("after %s: main model %q, want claude-opus kept", write.name, got.MainModel)
		}
	}
	if _, err := store.Delete("claude", "s1"); err != nil {
		t.Fatal(err)
	}
	if previous, err := store.NoteMainModel("claude", "s1", "claude-sonnet"); err != nil || previous != "" {
		t.Fatalf("after the session was unlinked: previous %q, err %v; want none recorded", previous, err)
	}
}

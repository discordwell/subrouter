package session

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// When a session was last answered (PATCHES §67) is the clock that a stranded
// chat gives up on, and its main model (§114) says when a switch releases it.
// Both belong to the session: every move keeps them, and the next process
// reads them.
func TestEveryMoveKeepsWhatBelongsToTheSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	store := unsyncedStore(t, path)
	at := time.Date(2026, 11, 19, 12, 46, 42, 0, time.UTC)
	for _, move := range []struct {
		name string
		do   func() error
	}{
		{"Put", func() error {
			_, err := store.Put("claude", "s1", "owner", "")
			_, noted := store.NoteMainModel("claude", "s1", "claude-opus", Place{})
			return errors.Join(err, noted, store.NoteAnswered("claude", "s1", at))
		}},
		{"Put on another account", func() error { _, err := store.Put("claude", "s1", "other", ""); return err }},
		{"CompareAndPut", func() error { _, _, err := store.CompareAndPut("claude", "s1", "other", "owner", ""); return err }},
		{"PutRefugee", func() error {
			_, _, err := store.PutRefugee("claude", "s1", "third", Refugee{Origin: "box-a/acct-a"}, 4, func(Assignment) bool { return true })
			return err
		}},
		{"Wait", func() error { return store.Wait("claude", "s1", Waiting{Peer: "box-a", Account: "acct-a"}) }},
	} {
		if err := move.do(); err != nil {
			t.Fatal(err)
		}
		if got, _ := unsyncedStore(t, path).Get("claude", "s1"); got.MainModel != "claude-opus" || !got.AnsweredAt.Equal(at) {
			t.Fatalf("after %s: main model %q, answered at %v", move.name, got.MainModel, got.AnsweredAt)
		}
	}
}

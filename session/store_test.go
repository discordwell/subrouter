package session

import (
	"path/filepath"
	"testing"
	"time"
)

// README: a teammate's address goes after 30 days, and the chat stays.
func TestNewStoreExpiresStaleUserEmailWithoutDroppingAssignment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	stale := time.Now().UTC().Add(-UserEmailRetention - time.Hour)
	writeAssignments(t, path, []Assignment{{AgentType: "codex", SessionID: "session-1", AccountID: "account-a",
		UserEmail: "alice@example.com", CreatedAt: stale, UpdatedAt: stale}})
	store, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := store.Get("codex", "session-1"); !ok || got.UserEmail != "" {
		t.Fatalf("assignment %+v, %t; want it kept without the address", got, ok)
	}
}

// A chat in use still counts as warm after a restart.
func TestTouchRefreshesActiveAssignmentRetentionTimestamp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	stale := time.Now().UTC().Add(-2 * sessionActivityWriteInterval)
	writeAssignments(t, path, []Assignment{{AgentType: "codex", SessionID: "session-1", AccountID: "account-a", CreatedAt: stale, UpdatedAt: stale}})
	for range 2 {
		store, err := NewStore(path)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := store.Get("codex", "session-1"); !ok || got.UpdatedAt.Before(stale) {
			t.Fatalf("assignment %+v, %t; want it used after %s", got, ok, stale)
		}
		if _, _, err := store.Touch("codex", "session-1"); err != nil {
			t.Fatal(err)
		}
		stale = stale.Add(sessionActivityWriteInterval)
	}
}

func TestCodexTurnScopedIDsUseOneStickyAssignment(t *testing.T) {
	store := unsyncedStore(t, filepath.Join(t.TempDir(), "sessions.json"))
	if _, err := store.Put("codex", "codex-session:4", "account-a", ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.Get("codex", "codex-session:7"); got.SessionID != "codex-session" || got.AccountID != "account-a" {
		t.Fatalf("a later turn of the chat is on %+v", got)
	}
}

// A late answer moves its chat only while nobody else has moved or pinned it.
// A move that names no person keeps the one that is there.
func TestStoreCompareAndPutPreservesNewerAssignment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	store := unsyncedStore(t, path)
	if _, err := store.Put("codex", "session-1", "original", "user@example.com"); err != nil {
		t.Fatal(err)
	}
	for _, move := range []struct{ from, to, on string }{
		{"original", "alternate", "alternate"},
		{"original", "stale", "alternate"},
	} {
		_, swapped, err := store.CompareAndPut("codex", "session-1", move.from, move.to, "")
		if err != nil || swapped != (move.to == move.on) {
			t.Fatalf("a move from %s to %s: moved %t, %v", move.from, move.to, swapped, err)
		}
		if got, _ := unsyncedStore(t, path).Get("codex", "session-1"); got.AccountID != move.on || got.UserEmail != "user@example.com" {
			t.Fatalf("after a move from %s to %s the chat is on %+v, want %s", move.from, move.to, got, move.on)
		}
	}
}

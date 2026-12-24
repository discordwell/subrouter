package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNewStoreExpiresStaleUserEmailWithoutDroppingAssignment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	stale := time.Now().UTC().Add(-UserEmailRetention - time.Hour)
	assignment := Assignment{
		AgentType: "codex", SessionID: "session-1", AccountID: "account-a",
		UserEmail: "alice@example.com", CreatedAt: stale, UpdatedAt: stale,
	}
	body, err := json.Marshal(map[string]Assignment{ScopedSessionKey("codex", "session-1"): assignment})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := store.Get("codex", "session-1")
	if !ok {
		t.Fatal("stale assignment was removed")
	}
	if got.UserEmail != "" {
		t.Fatalf("stale user email = %q, want empty", got.UserEmail)
	}
}

func TestTouchRefreshesActiveAssignmentRetentionTimestamp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	stale := time.Now().UTC().Add(-2 * sessionActivityWriteInterval)
	assignment := Assignment{
		AgentType: "codex", SessionID: "session-1", AccountID: "account-a",
		UserEmail: "alice@example.com", CreatedAt: stale, UpdatedAt: stale,
	}
	body, err := json.Marshal(map[string]Assignment{ScopedSessionKey("codex", "session-1"): assignment})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	touched, ok, err := store.Touch("codex", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("existing assignment was not touched")
	}
	if !touched.UpdatedAt.After(stale) {
		t.Fatalf("updated_at = %s, want after %s", touched.UpdatedAt, stale)
	}
	if touched.UserEmail != "alice@example.com" {
		t.Fatalf("touch changed user email to %q", touched.UserEmail)
	}

	reloaded, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	persisted, ok := reloaded.Get("codex", "session-1")
	if !ok || !persisted.UpdatedAt.Equal(touched.UpdatedAt) {
		t.Fatalf("persisted touch = %+v, ok=%t; want updated_at %s", persisted, ok, touched.UpdatedAt)
	}
}

func TestCodexTurnScopedIDsUseOneStickyAssignment(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put("codex", "codex-session:4", "account-a", ""); err != nil {
		t.Fatal(err)
	}

	assignment, ok := store.Get("codex", "codex-session:7")
	if !ok {
		t.Fatal("missing sticky assignment for later codex turn")
	}
	if assignment.SessionID != "codex-session" {
		t.Fatalf("SessionID = %q, want codex-session", assignment.SessionID)
	}
	if assignment.AccountID != "account-a" {
		t.Fatalf("AccountID = %q, want account-a", assignment.AccountID)
	}
	counts := store.CountByAccount()
	if counts["account-a"] != 1 {
		t.Fatalf("account-a count = %d, want 1", counts["account-a"])
	}
}

func TestStoreCompareAndPutPreservesNewerAssignment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	store, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put("codex", "session-1", "original", "user@example.com"); err != nil {
		t.Fatal(err)
	}

	assignment, swapped, err := store.CompareAndPut("codex", "session-1", "original", "alternate", "")
	if err != nil {
		t.Fatal(err)
	}
	if !swapped || assignment.AccountID != "alternate" || assignment.UserEmail != "user@example.com" {
		t.Fatalf("matching compare-and-put = (%+v, %v), want alternate with retained identity", assignment, swapped)
	}

	if _, err := store.Put("codex", "session-1", "forced", ""); err != nil {
		t.Fatal(err)
	}
	assignment, swapped, err = store.CompareAndPut("codex", "session-1", "alternate", "stale", "")
	if err != nil {
		t.Fatal(err)
	}
	if swapped || assignment.AccountID != "forced" {
		t.Fatalf("stale compare-and-put = (%+v, %v), want forced unchanged", assignment, swapped)
	}

	reloaded, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	persisted, ok := reloaded.Get("codex", "session-1")
	if !ok || persisted.AccountID != "forced" {
		t.Fatalf("persisted assignment = (%+v, %v), want forced", persisted, ok)
	}
}

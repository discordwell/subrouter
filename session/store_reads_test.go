package session

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Every request looks sessions up several times. Each lookup used to parse the
// whole file again: with 2,200 sessions that was 70% of a daemon's CPU, 1.2
// cores for four requests a second (PATCHES §150).
func TestALookupDoesNotReadAnUnchangedStoreAgain(t *testing.T) {
	store := storeOf(t, filepath.Join(t.TempDir(), "sessions.json"), 2000)
	store.Get("claude", "s-0")
	if allocs := testing.AllocsPerRun(20, func() { store.Get("claude", "s-7") }); allocs > 100 {
		t.Fatalf("a lookup in an unchanged store of 2,000 sessions made %.0f allocations; want it served from memory", allocs)
	}
}

// Two daemons share the file while one takes over from the other.
func TestAStoreSeesWhatAnotherProcessWrote(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	first := storeOf(t, path, 3)
	second, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	for turn := range 4 {
		writer, reader := first, second
		if turn%2 == 1 {
			writer, reader = second, first
		}
		account := fmt.Sprintf("account-%d", turn)
		if _, err := writer.Put("claude", "shared", account, ""); err != nil {
			t.Fatal(err)
		}
		if got, ok := reader.Get("claude", "shared"); !ok || got.AccountID != account {
			t.Fatalf("turn %d: the other store reads %+v (%v), want %s", turn, got, ok, account)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got, ok := first.Get("claude", "shared"); ok {
		t.Fatalf("the file is gone and the store still answers %+v", got)
	}
}

func TestAWriteThatFailedIsNotRemembered(t *testing.T) {
	store := storeOf(t, filepath.Join(t.TempDir(), "sessions.json"), 1)
	store.writeFile = func(string, []byte, os.FileMode) error { return errors.New("disk full") }
	if _, err := store.Put("claude", "s-0", "elsewhere", ""); err == nil {
		t.Fatal("calibration: the write did not fail")
	}
	if got, _ := store.Get("claude", "s-0"); got.AccountID != "account" {
		t.Fatalf("after a failed write the store answers %q, want what the file holds", got.AccountID)
	}
}

// A store that nothing writes to still drops what has expired.
func TestAnUnchangedStoreStillDropsExpiredEmails(t *testing.T) {
	store := storeOf(t, filepath.Join(t.TempDir(), "sessions.json"), 0)
	if _, err := store.Put("claude", "old", "account", "person@example.com"); err != nil {
		t.Fatal(err)
	}
	key := ScopedSessionKey("claude", "old")
	assignment := store.data.rows[key]
	assignment.UpdatedAt = time.Now().Add(-UserEmailRetention - time.Hour)
	store.data.put(key, assignment)
	store.swept = time.Now().Add(-2 * sweepEvery)
	if got, ok := store.Get("claude", "old"); !ok || got.UserEmail != "" {
		t.Fatalf("got %+v (%v), want the session without its email", got, ok)
	}
}

func storeOf(t *testing.T, path string, sessions int) *Store {
	t.Helper()
	store, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	seed(t, store, sessions)
	return store
}

// seed puts a store's first sessions in with one write.
func seed(t *testing.T, store *Store, sessions int) {
	t.Helper()
	err := store.saveWith(func(now time.Time) bool {
		for i := range sessions {
			store.data.put(ScopedSessionKey("claude", fmt.Sprintf("s-%d", i)), Assignment{
				AgentType: "claude", SessionID: fmt.Sprintf("s-%d", i), AccountID: "account", CreatedAt: now, UpdatedAt: now})
		}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
}

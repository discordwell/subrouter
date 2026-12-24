package session

import (
	"fmt"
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

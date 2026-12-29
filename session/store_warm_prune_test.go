package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// writeAssignments seeds a store file directly, the way a long-running daemon
// would have left it, so the prune runs on the next load.
func writeAssignments(t *testing.T, path string, assignments []Assignment) {
	t.Helper()
	data := make(map[string]Assignment, len(assignments))
	for _, assignment := range assignments {
		data[ScopedSessionKey(assignment.AgentType, assignment.SessionID)] = assignment
	}
	body, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

// coldHistory is n assignments all newer than a day-old one but outside the
// warm window, so a prune by UpdatedAt alone ranks the day-old one last.
func coldHistory(now time.Time, n int) []Assignment {
	out := make([]Assignment, 0, n)
	for index := 0; index < n; index++ {
		at := now.Add(-3*time.Hour + time.Duration(index)*time.Second)
		out = append(out, Assignment{
			AgentType: "claude", SessionID: "cold-" + strconv.Itoa(index), AccountID: "a",
			CreatedAt: at, UpdatedAt: at,
		})
	}
	return out
}

// PATCHES.md section 20: a warm session moves only when its account is
// evicted. The 512-entry prune is not an eviction; dropping a warm session's
// assignment re-picks it cold. A session this daemon is serving (a Get per
// turn) survives the prune even though its persisted UpdatedAt -- the day it
// was assigned, when the proxy does not Touch -- is the oldest in the store.
func TestPruneKeepsSessionInUseEvenWhenItsUpdatedAtIsOldest(t *testing.T) {
	now := time.Now().UTC()
	yesterday := now.Add(-20 * time.Hour)
	path := filepath.Join(t.TempDir(), "sessions.json")
	writeAssignments(t, path, append(coldHistory(now, MaxRetainedAssignments-1),
		Assignment{AgentType: "claude", SessionID: "warm", AccountID: "b", CreatedAt: yesterday, UpdatedAt: yesterday}))
	store := unsyncedStore(t, path)
	store.Get("claude", "warm")
	if _, err := store.Put("claude", "brand-new", "a", ""); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.Get("claude", "warm"); !ok {
		t.Fatal("the size prune dropped a session in active use")
	}
	if got := len(store.All()); got != MaxRetainedAssignments {
		t.Fatalf("store holds %d, want the cap %d (a cold entry pays instead)", got, MaxRetainedAssignments)
	}
}

// After a restart the in-memory record is gone, so warmth rides on the
// persisted UpdatedAt: anything updated within warmAssignmentRetention is kept
// even when that leaves the store over the cap. A box had 2,200 chats.
func TestPruneNeverDropsRecentlyUpdatedAssignments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	warm := coldHistory(time.Now().UTC().Add(3*time.Hour-warmAssignmentRetention()+time.Minute), MaxRetainedAssignments+20)
	writeAssignments(t, path, warm)
	if got := len(unsyncedStore(t, path).All()); got != len(warm) {
		t.Fatalf("retained %d assignments, want all %d warm ones", got, len(warm))
	}
}

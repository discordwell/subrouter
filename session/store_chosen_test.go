package session

import (
	"path/filepath"
	"testing"
)

// The record of a choice is there for the next process, and a session that is
// sent to where it is came there when it did.
func TestARecordSaysWhereTheSessionWasSent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	store := unsyncedStore(t, path)
	if _, err := store.Put("claude", "s1", "ann", ""); err != nil {
		t.Fatal(err)
	}
	var first Chosen
	for _, why := range []string{"first", "again"} {
		if err := store.Choose("claude", "s1", Chosen{Place: Place{Account: "ann"}, Why: why}); err != nil {
			t.Fatal(err)
		}
		got, _ := unsyncedStore(t, path).Get("claude", "s1")
		if why == "first" {
			first = got.Chosen
		}
		if got.Chosen != first || first.Why != "first" || first.At.IsZero() {
			t.Errorf("chosen %s: the next process reads %+v, want %+v", why, got.Chosen, first)
		}
	}
}

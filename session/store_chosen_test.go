package session

import (
	"path/filepath"
	"testing"
)

// The record of a choice says where the session was before by itself. It stays
// while the session does, through any other write, and the next process reads it.
func TestARecordSaysWhereTheSessionWasSent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	store, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	last := Chosen{}
	choose := func(to, want Chosen) {
		t.Helper()
		if err := store.Choose("claude", "s1", to); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Put("claude", "s1", "pin", "a@example.com"); err != nil {
			t.Fatal(err)
		}
		next, err := NewStore(path)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := next.Get("claude", "s1")
		if want.At = got.Chosen.At; got.Chosen != want {
			t.Errorf("%+v; want %+v", got.Chosen, want)
		}
		last = got.Chosen
	}
	ann, bee := Place{Account: "ann"}, Place{Account: "bee", On: "box"}
	if err := store.Choose("claude", "s1", Chosen{Place: ann}); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.Get("claude", "s1"); ok {
		t.Error("a choice made a record of a session that had none")
	}
	if _, err := store.Put("claude", "s1", "pin", ""); err != nil {
		t.Fatal(err)
	}
	choose(Chosen{Place: ann, Why: "first"}, Chosen{Place: ann, Why: "first"})
	at := last.At
	if choose(Chosen{Place: ann, Why: "again"}, Chosen{Place: ann, Why: "first"}); !last.At.Equal(at) {
		t.Error("staying is a new choice")
	}
	choose(Chosen{Place: bee, Why: "sooner", Left: "idle"}, Chosen{Place: bee, Why: "sooner", From: ann, Left: "idle"})
	choose(Chosen{Place: ann, Told: true}, Chosen{Place: ann, From: bee, Told: true})
}

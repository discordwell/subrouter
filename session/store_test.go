package session

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

// unsyncedStore replaces its file without waiting for the disk, for a test
// that writes thousands of times.
func unsyncedStore(t *testing.T, path string) *Store {
	t.Helper()
	store, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	store.writeFile = func(path string, body []byte, mode os.FileMode) error {
		if err := os.WriteFile(path+".new", body, mode); err != nil {
			return err
		}
		return os.Rename(path+".new", path)
	}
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

// Whatever moves a session, and whoever reads it after a restart, what belongs to it stays: when it was last answered,
// by which a stranded chat gives up on its box (PATCHES §67), its main model, by which a switch releases it (§114),
// whose it is, and since when and why it is where it is. A late answer moves it only while nobody else has moved or
// pinned it.
func TestEveryMoveKeepsWhatBelongsToTheSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	store := unsyncedStore(t, path)
	at := time.Date(2026, 11, 19, 12, 46, 42, 0, time.UTC)
	put := func(account, email string) error { _, err := store.Put("claude", "s", account, email); return err }
	answer := func(from, to string, moves bool) error {
		_, moved, err := store.CompareAndPut("claude", "s", from, to, "")
		if moved != moves {
			t.Errorf("an answer of %s says that it moved the chat to %s: %t", from, to, moved)
		}
		return err
	}
	sent := func(why string) error {
		return store.Choose("claude", "s", Chosen{Place: Place{Account: "ann"}, Why: why})
	}
	var first Chosen
	for _, step := range []struct {
		name string
		do   func() error
		on   string
	}{
		{"it begins", func() error {
			err := put("ann", "user@example.com")
			_, noted := store.NoteMainModel("claude", "s", "claude-opus", Place{})
			return errors.Join(err, noted, store.NoteAnswered("claude", "s", at), sent("first"))
		}, "ann"},
		{"it is sent to where it is", func() error { return sent("again") }, "ann"},
		{"it is moved", func() error { return put("bob", "") }, "bob"},
		{"an answer moves it", func() error { return answer("bob", "cid", true) }, "cid"},
		{"a late answer comes", func() error { return answer("bob", "ann", false) }, "cid"},
	} {
		if err := step.do(); err != nil {
			t.Fatal(step.name, err)
		}
		got, _ := unsyncedStore(t, path).Get("claude", "s")
		if first.At.IsZero() {
			first = got.Chosen
		}
		if got.AccountID != step.on || got.UserEmail != "user@example.com" || got.MainModel != "claude-opus" || !got.AnsweredAt.Equal(at) ||
			got.Chosen != first || first.Why != "first" || first.At.IsZero() {
			t.Fatalf("%s: the next process reads %+v, want it on %s with all else as before", step.name, got, step.on)
		}
	}
}

// README: a teammate's address goes after 30 days, and the chat stays.
func TestNewStoreExpiresStaleUserEmailWithoutDroppingAssignment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	stale := time.Now().UTC().Add(-UserEmailRetention - time.Hour)
	writeAssignments(t, path, []Assignment{{AgentType: "codex", SessionID: "session-1", AccountID: "account-a",
		UserEmail: "alice@example.com", CreatedAt: stale, UpdatedAt: stale}})
	if got, ok := unsyncedStore(t, path).Get("codex", "session-1"); !ok || got.UserEmail != "" {
		t.Fatalf("assignment %+v, %t; want it kept without the address", got, ok)
	}
}

// A chat in use still counts as warm after a restart. Codex numbers the turns of a chat in its id, and all are one chat.
func TestAChatInUseIsWarmAfterARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	stale := time.Now().UTC().Add(-2 * sessionActivityWriteInterval)
	writeAssignments(t, path, []Assignment{{AgentType: "codex", SessionID: "chat:4", AccountID: "account-a", CreatedAt: stale, UpdatedAt: stale}})
	if _, _, err := unsyncedStore(t, path).Touch("codex", "chat:7"); err != nil {
		t.Fatal(err)
	}
	if got, _ := unsyncedStore(t, path).Get("codex", "chat:9"); got.AccountID != "account-a" || !got.UpdatedAt.After(stale) {
		t.Fatalf("the next process reads %+v, want it used after %s", got, stale)
	}
}

// Every request looks sessions up several times. Each lookup used to parse the
// whole file again: with 2,200 sessions that was 70% of a daemon's CPU, 1.2
// cores for four requests a second (PATCHES §150).
func TestALookupDoesNotReadAnUnchangedStoreAgain(t *testing.T) {
	store := unsyncedStore(t, filepath.Join(t.TempDir(), "sessions.json"))
	seed(t, store, 2000)
	store.Get("claude", "s-0")
	if allocs := testing.AllocsPerRun(20, func() { store.Get("claude", "s-7") }); allocs > 100 {
		t.Fatalf("a lookup in an unchanged store of 2,000 sessions made %.0f allocations; want it served from memory", allocs)
	}
}

// A power loss can leave this file torn or empty. A daemon that starts on such a one starts, where it met the same
// error at each start for ever. One that runs knows more than the file: its chats stay where they are, also while the
// disk is full, or each would go on elsewhere without its cache (PATCHES §20, §28). A person finds the torn bytes.
func TestATornFileCostsNoStartAndNoChat(t *testing.T) {
	const torn = `{"claude:warm": {"agent_ty`
	for _, behind := range []bool{false, true} { // as a command has the store, and as the daemon has it
		synctest.Test(t, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sessions.json")
			aside := func() (bodies []string) {
				found, _ := filepath.Glob(path + ".corrupt-*")
				for _, name := range found {
					body, _ := os.ReadFile(name)
					bodies = append(bodies, string(body))
				}
				return bodies
			}
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			store := unsyncedStore(t, path)
			if len(aside()) != 1 {
				t.Error("nothing tells that the file was empty at the start")
			}
			time.Sleep(time.Second) // a copy is named by its moment
			for _, agent := range []string{"claude", "codex"} {
				if _, err := store.Put(agent, "warm", "ann", ""); err != nil {
					t.Fatal(err)
				}
			}
			if behind {
				store.SaveBehind()
			}
			stays := func(when string, store *Store) {
				t.Helper()
				for _, agent := range []string{"claude", "codex"} {
					if got, _ := store.Get(agent, "warm"); got.AccountID != "ann" {
						t.Errorf("%s the %s chat is on %q", when, agent, got.AccountID)
					}
				}
				time.Sleep(time.Minute)
			}
			write := store.writeFile
			store.writeFile = func(string, []byte, os.FileMode) error { return errors.New("no space left on device") }
			if err := os.WriteFile(path, []byte(torn), 0o600); err != nil {
				t.Fatal(err)
			}
			stays("on a torn file and a full disk", store)
			if !behind {
				if _, err := store.Put("claude", "new", "ann", ""); err == nil {
					t.Error("a command is not told that nothing was saved")
				}
			}
			stays("still", store)
			if body, _ := os.ReadFile(path); string(body) != torn || len(aside()) != 1 {
				t.Errorf("a disk that takes nothing has %q, and %d copies", body, len(aside()))
			}
			store.mu.Lock() // its timer saves too
			store.writeFile = write
			store.mu.Unlock()
			stays("once the disk has room", store)
			stays("for the next process", unsyncedStore(t, path))
			if all := aside(); len(all) != 2 || all[1] != torn {
				t.Errorf("beside the file lie %q", all)
			}
		})
	}
}

// Whoever comes from a build that counted nothing has chats of days whose sums begin today, and those looked whole (2026-12-29). A record
// says since when it is counted, also after a build of before has written the file without that word.
func TestAChatOlderThanTheCountingSaysSinceWhen(t *testing.T) {
	path, now := filepath.Join(t.TempDir(), "sessions.json"), time.Now().UTC().Truncate(time.Second)
	at := func(ago time.Duration) time.Time { return now.Add(-ago) }
	row := func(id string, ago time.Duration, counted ...Spent) Assignment {
		return Assignment{AgentType: "claude", SessionID: id, AccountID: "a", CreatedAt: at(ago), UpdatedAt: now, Spent: counted}
	}
	turn := func(ago time.Duration) Spent {
		return Spent{Place: Place{Account: "a"}, From: at(ago), To: at(ago), InputTokens: 1}
	}
	for name, test := range map[string]struct {
		file []Assignment
		want map[string]time.Time
	}{
		"nobody counted": {[]Assignment{row("old", 36*time.Hour)}, map[string]time.Time{"old": now, "new": {}}},
		"counted for an hour, without this word": {[]Assignment{row("old", 36*time.Hour, turn(50*time.Minute)), row("quiet", 36*time.Hour), row("first", 61*time.Minute, turn(time.Hour)), row("later", 30*time.Minute, turn(20*time.Minute))},
			map[string]time.Time{"old": at(time.Hour), "quiet": at(time.Hour), "later": {}, "new": {}}},
	} {
		writeAssignments(t, path, test.file)
		for _, when := range []string{"at the first start", "at the next one"} {
			store, err := NewStore(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Put("claude", "new", "a", ""); err != nil {
				t.Fatal(err)
			}
			store.Spend("claude", []string{"old"}, turn(0))
			for id, want := range test.want {
				got, _ := store.Get("claude", id)
				if since := got.UncountedBefore(); since.Sub(want).Abs() > 5*time.Second {
					t.Errorf("%s, %s: %s is counted since %v, want %v", name, when, id, since, want)
				}
			}
			if err := store.SaveAtOnce(); err != nil {
				t.Fatal(err)
			}
		}
	}
}

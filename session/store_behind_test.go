package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Each answer once wrote the whole file again: with 2,200 sessions that was an
// eighth of a box's processor time (PATCHES §154). A daemon saves many changes
// together, and what a crash can lose stays bounded.
func TestADaemonSavesManyChangesTogether(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "sessions.json")
		store := unsyncedStore(t, path)
		seed(t, store, 100)
		store.SaveBehind()
		var writes atomic.Int32
		write := store.writeFile
		store.writeFile = func(path string, body []byte, mode os.FileMode) error {
			writes.Add(1)
			return write(path, body, mode)
		}
		_, err := store.Put("claude", "s-0", "moved", "")
		var last time.Time
		for turn := range 100 {
			last = time.Now()
			err = errors.Join(err, store.NoteAnswered("claude", fmt.Sprintf("s-%d", turn), last))
			time.Sleep(100 * time.Millisecond)
		}
		if got, _ := unsyncedStore(t, path).Get("claude", "s-0"); err != nil || got.AccountID != "moved" || writes.Load() > 5 {
			t.Errorf("after 100 turns in 10 seconds the file was written %d times and has %+v, want few and the move (%v)", writes.Load(), got, err)
		}
		time.Sleep(timesSavedWithin)
		synctest.Wait()
		if got, _ := unsyncedStore(t, path).Get("claude", "s-99"); !got.AnsweredAt.Equal(last) {
			t.Errorf("a minute after an answer the file has %v, want %v", got.AnsweredAt, last)
		}
	})
}

// During an update two daemons have one file. Neither loses what the other did: the file ends as one store leaves it
// that writes each change at once, in the bytes that every version and every script reads. And however sessions change,
// the counts of each account's chats equal a recount, or new chats would all go to one account.
func TestDaemonsThatSaveBehindLoseNothingOfEachOthers(t *testing.T) {
	worlds := uint64(4)
	if testing.Short() {
		worlds = 1
	}
	for world := range worlds {
		synctest.Test(t, func(t *testing.T) {
			rng := rand.New(rand.NewPCG(world, 154))
			dir := t.TempDir()
			path := filepath.Join(dir, "sessions.json")
			atOnce, daemons := unsyncedStore(t, filepath.Join(dir, "at-once.json")), []*Store{unsyncedStore(t, path), unsyncedStore(t, path)}
			for _, daemon := range daemons {
				daemon.SaveBehind()
			}
			recount := func(store *Store) {
				again := map[Holder]int{}
				for _, chat := range store.All() {
					again[Holder{chat.AgentType, chat.AccountID}]++
				}
				if counts := store.Counts(); !maps.Equal(counts, again) {
					t.Fatalf("world %d: the counts are %v, and a recount gives %v", world, counts, again)
				}
			}
			for range 400 {
				// Each daemon has the sessions of its own turns, and any may be
				// removed by hand on either, once both know of it. The turns of
				// one that moved may end on either too.
				which, kind := rng.IntN(2), rng.IntN(10)
				agent, id := []string{"claude", "codex", "Claude"}[rng.IntN(3)], fmt.Sprintf("%d-%d:%d", which, rng.IntN(60), rng.IntN(2))
				account := fmt.Sprintf("account-%d", rng.IntN(5))
				if kind >= 8 {
					which = rng.IntN(2)
					time.Sleep(2 * timesSavedWithin)
					synctest.Wait()
				}
				for _, store := range []*Store{daemons[which], atOnce} {
					var err error
					switch kind {
					case 0, 1:
						_, err = store.Put(agent, id, account, "")
					case 2:
						on, _ := store.Get(agent, id)
						_, _, err = store.CompareAndPut(agent, id, on.AccountID, account, "")
					case 3, 4:
						err = store.NoteAnswered(agent, id, time.Now())
					case 5, 6:
						_, err = store.NoteMainModel(agent, id, account, Place{})
					case 7:
						_, _, err = store.Touch(agent, id)
					case 8:
						_, err = store.Delete(agent, id)
					case 9: // a power of two, so that no order of adding rounds
						store.Spend(agent, []string{"none", id}, Spent{Place: Place{Account: account}, From: time.Now(), To: time.Now(), InputTokens: 7, CostUSD: 0.25})
					}
					if err != nil {
						t.Fatal(err)
					}
					recount(store)
				}
				if time.Sleep(time.Duration(rng.IntN(900)) * time.Millisecond); kind == 8 {
					time.Sleep(2 * timesSavedWithin) // or the other daemon goes on with what is no more
				}
			}
			for _, daemon := range append(daemons, atOnce) {
				if err := daemon.SaveAtOnce(); err != nil {
					t.Fatal(err)
				}
			}
			got, _ := os.ReadFile(path)
			want, _ := os.ReadFile(atOnce.path)
			var sessions map[string]Assignment
			err := json.Unmarshal(got, &sessions)
			plain, _ := json.MarshalIndent(sessions, "", "  ")
			if err != nil || len(sessions) == 0 || string(got) != string(want) || string(got) != string(plain) {
				t.Fatalf("world %d: the two daemons left\n%s\nwriting at once leaves\n%s\nand its sessions encode as\n%s", world, got, want, plain)
			}
			seed(t, atOnce, MaxRetainedAssignments+20)
			time.Sleep(warmAssignmentRetention() + time.Hour)
			recount(atOnce) // of those that nobody used for so long, the oldest are dropped
		})
	}
}

// Where two processes changed one session, the outcome is as if each had
// written at once: the later one stands where both changed the same thing.
func TestAChangeNotSavedYetJoinsWhatAnotherProcessWrote(t *testing.T) {
	moves := func(session, account string) func(*Store) {
		return func(s *Store) { _, _ = s.Put("claude", session, account, "") }
	}
	answers := func(s *Store) { _ = s.NoteAnswered("claude", "chat", time.Now()) }
	goesOnAs := func(model string) func(*Store) {
		return func(s *Store) { _, _ = s.NoteMainModel("claude", "chat", model, Place{}) }
	}
	removes := func(s *Store) { _, _ = s.Delete("claude", "chat") }
	for name, c := range map[string]struct {
		ours, theirs func(store *Store)
		on           string // "" for a chat that is gone
		answered     bool
	}{
		"we answered, they moved it":                   {answers, moves("chat", "b"), "b", true},
		"we moved it, they answered":                   {moves("chat", "b"), answers, "b", true},
		"we answered, they went on with another model": {answers, goesOnAs("fable"), "a", true},
		"both moved it":                                {moves("chat", "b"), moves("chat", "c"), "c", false},
		"we answered, they removed it":                 {answers, removes, "", false},
		"we removed it, they changed another":          {removes, moves("other", "c"), "", false},
		"we removed it, they placed it":                {removes, moves("chat", "c"), "c", false},
	} {
		synctest.Test(t, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sessions.json")
			ours, theirs := unsyncedStore(t, path), unsyncedStore(t, path)
			moves("chat", "a")(ours)
			goesOnAs("opus")(ours)
			time.Sleep(time.Hour)
			ours.SaveBehind()
			c.ours(ours)
			time.Sleep(time.Millisecond)
			c.theirs(theirs)
			check := func(where string, store *Store) {
				got, there := store.Get("claude", "chat")
				if there != (c.on != "") || got.AccountID != c.on || c.answered == got.AnsweredAt.IsZero() {
					t.Errorf("%s, %s: %+v (%v)", name, where, got, there)
				}
				if there && got.MainModel != "opus" && got.Warm(time.Now())["opus"].Account != "a" {
					t.Errorf("%s, %s: when it comes back to opus nobody knows that its cache is on a: %+v", name, where, got)
				}
			}
			check("in memory at once", ours)
			if err := ours.SaveAtOnce(); err != nil {
				t.Error(err)
			}
			check("on the file", unsyncedStore(t, path))
		})
	}
}

// A disk that does not answer holds up no turn, and one that is full loses
// nothing: the daemon keeps what it has and saves it later.
func TestAStuckOrFullDiskHoldsUpNoTurnAndLosesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "sessions.json")
		store := unsyncedStore(t, path)
		seed(t, store, 1)
		store.SaveBehind()
		write, answers := store.writeFile, make(chan error)
		store.writeFile = func(path string, body []byte, mode os.FileMode) error {
			if err := <-answers; err != nil {
				return err
			}
			return write(path, body, mode)
		}
		place := func(id string) {
			begun := time.Now()
			_, err := store.Put("claude", id, "account", "")
			if got, _ := store.Get("claude", id); err != nil || got.AccountID != "account" || time.Since(begun) != 0 {
				t.Errorf("%s: it is on %q after %s (%v)", id, got.AccountID, time.Since(begun), err)
			}
		}
		place("first")
		time.Sleep(time.Hour)
		place("while the disk is stuck")
		answers <- errors.New("disk full")
		close(answers)
		time.Sleep(saveRetriedAfter + time.Second) // nobody asks for anything meanwhile
		synctest.Wait()
		for _, id := range []string{"first", "while the disk is stuck", "s-0"} {
			if got, _ := unsyncedStore(t, path).Get("claude", id); got.AccountID != "account" {
				t.Errorf("%s: the file has it on %q", id, got.AccountID)
			}
		}
	})
}

package session

import (
	"encoding/json"
	"errors"
	"fmt"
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
// together, and what a crash can lose stays bounded: a second of placements, a
// minute of answered-at times.
func TestADaemonSavesManyChangesTogether(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "sessions.json")
		store := unsyncedStore(t, path)
		seed(t, store, 600)
		store.SaveBehind()
		var writes atomic.Int32
		write := store.writeFile
		store.writeFile = func(path string, body []byte, mode os.FileMode) error {
			writes.Add(1)
			return write(path, body, mode)
		}
		onFile := func(sessionID string) Assignment {
			t.Helper()
			got, _ := unsyncedStore(t, path).Get("claude", sessionID)
			return got
		}

		for turn := range 100 {
			id := fmt.Sprintf("s-%d", turn)
			if turn%10 == 0 {
				id = fmt.Sprintf("new-%d", turn)
				if _, err := store.Put("claude", id, "account", ""); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.NoteAnswered("claude", id, time.Now()); err != nil {
				t.Fatal(err)
			}
			time.Sleep(100 * time.Millisecond)
		}
		time.Sleep(placementSavedWithin)
		synctest.Wait()
		if n := writes.Load(); n > 11 {
			t.Fatalf("100 turns in 10 seconds wrote the file %d times; want one write a second at most", n)
		}
		if got := onFile("new-90"); got.AccountID != "account" {
			t.Fatalf("a second after a placement the file has %+v", got)
		}

		time.Sleep(timesSavedWithin)
		synctest.Wait()
		writes.Store(0)
		at := time.Now()
		if err := store.NoteAnswered("claude", "s-500", at); err != nil {
			t.Fatal(err)
		}
		time.Sleep(timesSavedWithin - time.Second)
		synctest.Wait()
		if n := writes.Load(); n != 0 {
			t.Fatalf("an answer alone was written %d times within a minute; want none", n)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if got := onFile("s-500"); !got.AnsweredAt.Equal(at) {
			t.Fatalf("a minute after an answer the file has %v, want %v", got.AnsweredAt, at)
		}
	})
}

// A process that leaves saves first, and what it still changes is saved at
// once: the one that takes over reads the same file.
func TestALeavingDaemonSavesFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "sessions.json")
		leaving, next := unsyncedStore(t, path), unsyncedStore(t, path)
		leaving.SaveBehind()
		next.SaveBehind()
		for step, account := range []string{"before it leaves", "after"} {
			if _, err := leaving.Put("claude", "chat", account, ""); err != nil {
				t.Fatal(err)
			}
			if step == 0 {
				if err := leaving.SaveAtOnce(); err != nil {
					t.Fatal(err)
				}
			}
			if got, _ := next.Get("claude", "chat"); got.AccountID != account {
				t.Fatalf("placed %s: the next process reads %+v", account, got)
			}
		}
	})
}

// Two daemons that both save behind lose nothing of each other's: the file
// ends as one store that writes each change at once leaves it.
func TestDaemonsThatSaveBehindLoseNothingOfEachOthers(t *testing.T) {
	for seed := range uint64(8) {
		synctest.Test(t, func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, 154))
			dir := t.TempDir()
			atOnce := unsyncedStore(t, filepath.Join(dir, "at-once.json"))
			path := filepath.Join(dir, "sessions.json")
			daemons := []*Store{unsyncedStore(t, path), unsyncedStore(t, path)}
			for _, daemon := range daemons {
				daemon.SaveBehind()
			}
			for range 400 {
				// Each daemon has the sessions of its own turns, and any may be
				// removed by hand on either, once both know of it.
				which := rng.IntN(2)
				id := fmt.Sprintf("%d-%d", which, rng.IntN(60))
				account := fmt.Sprintf("account-%d", rng.IntN(5))
				kind := rng.IntN(8)
				if kind == 7 {
					which = rng.IntN(2)
					time.Sleep(2 * timesSavedWithin)
					synctest.Wait()
				}
				for _, store := range []*Store{daemons[which], atOnce} {
					var err error
					switch kind {
					case 0, 1:
						_, err = store.Put("claude", id, account, "")
					case 2:
						on, _ := store.Get("claude", id)
						_, _, err = store.CompareAndPut("claude", id, on.AccountID, account, "")
					case 3:
						_, _, err = store.PutRefugee("claude", id, account, Refugee{Origin: "box", PlacedAt: time.Now()}, 99, func(Assignment) bool { return true })
					case 4:
						err = store.NoteAnswered("claude", id, time.Now())
					case 5:
						_, _, err = store.NoteHeld("claude", id, time.Now(), time.Minute)
					case 6:
						_, err = store.NoteMainModel("claude", id, account)
					case 7:
						_, err = store.Delete("claude", id)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(time.Duration(rng.IntN(900)) * time.Millisecond)
			}
			for _, daemon := range daemons {
				if err := daemon.SaveAtOnce(); err != nil {
					t.Fatal(err)
				}
			}
			got, want := fileOf(t, path), fileOf(t, atOnce.path)
			if got != want {
				t.Fatalf("seed %d: the two daemons left\n%s\nand writing at once leaves\n%s", seed, got, want)
			}
		})
	}
}

// fileOf is a store's file, which must be what json.MarshalIndent makes of its
// sessions: every version and every script reads it.
func fileOf(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var sessions map[string]Assignment
	if err := json.Unmarshal(body, &sessions); err != nil {
		t.Fatal(err)
	}
	plain, err := json.MarshalIndent(sessions, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if string(plain) != string(body) {
		t.Fatalf("the file is\n%s\nand its sessions encode as\n%s", body, plain)
	}
	return string(body)
}

// Where two processes changed one session, the outcome is as if each had
// written at once: the later one stands where both changed the same thing.
func TestAChangeNotSavedYetJoinsWhatAnotherProcessWrote(t *testing.T) {
	all := func(Assignment) bool { return true }
	for name, tc := range map[string]struct {
		ours, theirs func(store *Store)
		want         func(got Assignment, ok bool) bool
	}{
		"we answered, they moved it": {
			func(s *Store) { s.NoteAnswered("claude", "chat", time.Now()) },
			func(s *Store) { s.Put("claude", "chat", "b", "") },
			func(got Assignment, ok bool) bool { return got.AccountID == "b" && !got.AnsweredAt.IsZero() },
		},
		"we moved it, they answered": {
			func(s *Store) { s.Put("claude", "chat", "b", "") },
			func(s *Store) { s.NoteAnswered("claude", "chat", time.Now()) },
			func(got Assignment, ok bool) bool { return got.AccountID == "b" && !got.AnsweredAt.IsZero() },
		},
		"both moved it": {
			func(s *Store) { s.Put("claude", "chat", "b", "") },
			func(s *Store) { s.Put("claude", "chat", "c", "") },
			func(got Assignment, ok bool) bool { return got.AccountID == "c" },
		},
		"we answered, they removed it": {
			func(s *Store) { s.NoteAnswered("claude", "chat", time.Now()) },
			func(s *Store) { s.Delete("claude", "chat") },
			func(_ Assignment, ok bool) bool { return !ok },
		},
		"we removed it, they changed another": {
			func(s *Store) { s.Delete("claude", "chat") },
			func(s *Store) { s.Put("claude", "other", "c", "") },
			func(_ Assignment, ok bool) bool { return !ok },
		},
		"we removed it, they placed it": {
			func(s *Store) { s.Delete("claude", "chat") },
			func(s *Store) { s.Put("claude", "chat", "c", "") },
			func(got Assignment, ok bool) bool { return got.AccountID == "c" },
		},
		"we marked it waiting, they named its model": {
			func(s *Store) { s.Wait("claude", "chat", Waiting{Peer: "box"}) },
			func(s *Store) { s.NoteMainModel("claude", "chat", "claude-opus") },
			func(got Assignment, ok bool) bool {
				return got.Waiting != nil && got.MainModel == "claude-opus" && got.AccountID == "a"
			},
		},
		"we named its model, they made it a refugee": {
			func(s *Store) { s.NoteMainModel("claude", "chat", "claude-opus") },
			func(s *Store) {
				s.PutRefugee("claude", "chat", "c", Refugee{Origin: "box", PlacedAt: time.Now()}, 4, all)
			},
			func(got Assignment, ok bool) bool {
				return got.Refugee != nil && got.MainModel == "claude-opus" && got.AccountID == "c"
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "sessions.json")
				ours, theirs := unsyncedStore(t, path), unsyncedStore(t, path)
				if _, err := ours.Put("claude", "chat", "a", ""); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Hour)
				ours.SaveBehind()
				tc.ours(ours)
				time.Sleep(time.Millisecond)
				tc.theirs(theirs)
				if got, ok := ours.Get("claude", "chat"); !tc.want(got, ok) {
					t.Fatalf("at once, in memory: %+v (%v)", got, ok)
				}
				if err := ours.SaveAtOnce(); err != nil {
					t.Fatal(err)
				}
				if got, ok := unsyncedStore(t, path).Get("claude", "chat"); !tc.want(got, ok) {
					t.Fatalf("on the file: %+v (%v)", got, ok)
				}
			})
		})
	}
}

// A disk that does not answer holds up no turn, and one that is full loses
// nothing: the daemon keeps what it has and saves it later.
func TestAStuckOrFullDiskHoldsUpNoTurnAndLosesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "sessions.json")
		store := unsyncedStore(t, path)
		seed(t, store, 3)
		store.SaveBehind()
		write, answers := store.writeFile, make(chan error)
		store.writeFile = func(path string, body []byte, mode os.FileMode) error {
			if err := <-answers; err != nil {
				return err
			}
			return write(path, body, mode)
		}
		place := func(id string) {
			t.Helper()
			begun := time.Now()
			if _, err := store.Put("claude", id, "account", ""); err != nil {
				t.Fatal(err)
			}
			if got, ok := store.Get("claude", id); !ok || got.AccountID != "account" {
				t.Fatalf("%s: got %+v (%v)", id, got, ok)
			}
			if took := time.Since(begun); took != 0 {
				t.Fatalf("placing %s waited %s for the disk", id, took)
			}
		}
		place("first")
		time.Sleep(time.Hour)
		place("while the disk is stuck")
		answers <- errors.New("disk full")
		synctest.Wait()
		place("after a failed write")
		close(answers)
		time.Sleep(time.Second)
		synctest.Wait()
		onFile := unsyncedStore(t, path)
		for _, id := range []string{"first", "while the disk is stuck", "after a failed write", "s-0"} {
			if got, ok := onFile.Get("claude", id); !ok || got.AccountID != "account" {
				t.Errorf("%s: the file has %+v (%v)", id, got, ok)
			}
		}
	})
}

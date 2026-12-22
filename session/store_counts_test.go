package session

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

// The counts are kept as sessions change and not counted again, so whatever
// happens to the sessions they must equal a plain recount: use, moves,
// removals, a write by another process, and the idle limit past which the
// store drops a session (PATCHES §154).
func TestKeptCountsEqualARecountWhateverHappens(t *testing.T) {
	dropped, foreign := 0, 0
	for seed := range uint64(6) {
		synctest.Test(t, func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, 154))
			path := filepath.Join(t.TempDir(), "sessions.json")
			ours, theirs := unsyncedStore(t, path), unsyncedStore(t, path)
			if seed%2 == 1 {
				ours.SaveBehind()
			}
			account := func() string { return fmt.Sprintf("account-%d", rng.IntN(6)) }
			session := func() Ref {
				ref := Ref{AgentType: []string{"claude", "codex", "pi", "Claude"}[rng.IntN(4)], SessionID: fmt.Sprintf("s-%d", rng.IntN(900))}
				if rng.IntN(4) == 0 {
					ref.SessionID += ":turn"
				}
				return ref
			}
			if err := ours.saveWith(func(now time.Time) bool {
				for range 700 {
					ref, used := session(), now.Add(-time.Duration(rng.IntN(120))*time.Minute)
					key, assignment := blank(ref.AgentType, ref.SessionID, used)
					assignment.AccountID = account()
					ours.data.put(key, assignment)
				}
				return true
			}); err != nil {
				t.Fatal(err)
			}
			for step := range 200 {
				store := ours
				if rng.IntN(4) == 0 {
					store, foreign = theirs, foreign+1
				}
				at, before := session(), ours.All()
				what, err := randomChange(store, rng, at, account, session)
				if err != nil {
					t.Fatalf("seed %d step %d, %s: %v", seed, step, what, err)
				}

				counts := ours.Counts()
				all := ours.All()
				kept := map[string]bool{}
				live := map[string]bool{ScopedSessionKey(at.AgentType, at.SessionID): true, "claude:unknown": true}
				want, wantLive := map[Holder]int{}, map[Holder]int{}
				for _, assignment := range all {
					holder := Holder{assignment.AgentType, assignment.AccountID}
					want[holder]++
					key := ScopedSessionKey(assignment.AgentType, assignment.SessionID)
					kept[key] = true
					if live[key] || rng.IntN(20) == 0 {
						live[key] = true
						wantLive[holder]++
					}
				}
				for _, was := range before {
					if !kept[ScopedSessionKey(was.AgentType, was.SessionID)] && what != "a removal" && what != "removals" {
						dropped++
					}
				}
				if !maps.Equal(counts, want) {
					t.Fatalf("seed %d step %d, %s: counts\n%v, a recount gives\n%v", seed, step, what, counts, want)
				}
				if got := ours.CountsOf(maps.Keys(live)); !maps.Equal(got, wantLive) {
					t.Fatalf("seed %d step %d, %s: counts of %d sessions\n%v, a recount gives\n%v", seed, step, what, len(live), got, wantLive)
				}
			}
		})
	}
	if dropped == 0 || foreign == 0 {
		t.Fatalf("calibration: %d idle sessions were dropped and the other process wrote %d times; want both", dropped, foreign)
	}
}

// randomChange does one thing that can happen to a store, and names it.
func randomChange(store *Store, rng *rand.Rand, at Ref, account func() string, session func() Ref) (what string, err error) {
	switch rng.IntN(11) {
	case 0, 1:
		for range 1 + rng.IntN(40) {
			at := session()
			if _, err := store.Put(at.AgentType, at.SessionID, account(), ""); err != nil {
				return "placements", err
			}
		}
		return "placements", nil
	case 2:
		if on, ok := store.Get(at.AgentType, at.SessionID); ok {
			_, _, err = store.CompareAndPut(at.AgentType, at.SessionID, on.AccountID, account(), "")
		}
		return "a move", err
	case 3:
		_, _, err = store.PutRefugee(at.AgentType, at.SessionID, account(), Refugee{Origin: "box"}, 9, func(Assignment) bool { return true })
		return "a refugee", err
	case 4:
		_, err = store.Delete(at.AgentType, at.SessionID)
		return "a removal", err
	case 5:
		_, err = store.DeleteMany([]Ref{at, session(), session(), session()})
		return "removals", err
	case 6:
		return "a wait", store.Wait(at.AgentType, at.SessionID, Waiting{Peer: "box", Account: account(), Since: time.Now()})
	case 7:
		_, err = store.NoteMainModel(at.AgentType, at.SessionID, "claude-opus")
		return "a main model", err
	case 8:
		_, _, err = store.Touch(at.AgentType, at.SessionID)
		return "use", err
	case 9:
		return "an answer", store.NoteAnswered(at.AgentType, at.SessionID, time.Now())
	default:
		time.Sleep(time.Duration(rng.IntN(50)) * time.Minute)
		return "time", nil
	}
}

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

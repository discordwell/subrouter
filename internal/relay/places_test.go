package relay

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func named(t *testing.T, names ...string) *Front {
	var boxes []*Box
	for _, name := range names {
		boxes = append(boxes, &Box{Name: name})
	}
	return NewFront(t.Context(), func() []*Box { return boxes }, slog.New(slog.DiscardHandler))
}

// lives is the name that a test gives the box where a chat is warm, "" for none.
func (f *Front) lives(session string) string {
	at, _ := f.places.find(placeKeyOf("claude:" + session))
	switch {
	case !at.warm():
		return ""
	case at.box == ThisMachine:
		return "here"
	}
	return at.box
}

func chat(session string) placeKey { return placeKey{agent: "claude", session: session} }

// A front starts with the places that the one before it left. A subagent has its own, one that a client pinned is
// nobody else's, and a chat that only ever used a small model goes on where such a turn takes it (2026-12-26). A torn
// file costs what stood in it and nothing else.
func TestAFrontStartsWithThePlacesOfTheOneBefore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peer-holds.json")
	f := named(t, "a", "b")
	keys := map[string]placeKey{"chat": chat("s"), "subagent": {agent: "claude", session: "s", subagent: "7"},
		"pinned": {agent: "claude", session: "s", pin: "p"}, "small": chat("haiku")}
	for name, box := range map[string]string{"chat": "a", "subagent": "b", "pinned": "b", "small": "b"} {
		f.places.set(keys[name], place{box: box, account: "x", small: name == "small"})
	}
	next := func() *Front {
		_, _ = f.Save(path, true)
		n := named(t, "a", "b")
		_, _ = n.Save(path, true)
		return n
	}
	n := next()
	for name, want := range map[string]string{"chat": "a", "subagent": "b", "pinned": "", "small": "b"} {
		if at, _ := n.places.find(keys[name]); at.box != want {
			t.Errorf("after a restart the %s is on %q, want %q", name, at.box, want)
		}
	}
	if n.places.set(keys["small"], place{box: "a", small: true}); n.lives("haiku") != "a" {
		t.Error("after a restart a chat on a small model stays on b, with each turn answered by a")
	}
	torn := strings.TrimSuffix(path, ".json") + "-b.json"
	if err := os.WriteFile(torn, []byte(`{"claude:`), 0o600); err != nil {
		t.Fatal(err)
	}
	last := named(t, "a", "b")
	_, err := last.Save(path, true)
	if raw, _ := os.ReadFile(torn); err == nil || last.lives("s") != "a" || !json.Valid(raw) {
		t.Errorf("a torn file beside it (%v): %v, and it holds %q now", err, last.Places(), raw)
	}
}

// Whatever the order in which two fronts note a chat and save, both end with its
// later use, and then nobody writes any more.
func TestTwoFrontsAgreeInEveryOrder(t *testing.T) {
	for _, order := range orders([]string{"the older one notes", "the next one notes", "the older one saves", "the next one saves"}) {
		synctest.Test(t, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "peer-holds.json")
			older, next := named(t, "a", "b"), named(t, "a", "b")
			var later string
			save := func(f *Front) (wrote bool) {
				wrote, err := f.Save(path, true)
				if err != nil {
					t.Error(err)
				}
				return wrote
			}
			for _, step := range order {
				switch step {
				case "the older one notes":
					later = "a"
					older.places.set(chat("s"), place{box: later})
				case "the next one notes":
					later = "b"
					next.places.set(chat("s"), place{box: later})
				case "the older one saves":
					save(older)
				default:
					save(next)
				}
				time.Sleep(time.Second)
			}
			save(older) // it ends
			save(next)
			save(older)
			if wrote := save(next); wrote || older.lives("s") != later || next.lives("s") != later {
				t.Errorf("in the order %q it is on %s and on %s, want %s (written again: %t)", order, older.lives("s"), next.lives("s"), later, wrote)
			}
		})
	}
}

// The first box is taken off the list while the daemon is down, or the order
// changes. Each chat still goes to the box that has it.
func TestAPlaceBelongsToABoxAndNotToARank(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peer-holds.json")
	was := named(t, "a", "b", "c")
	for _, box := range []string{"a", "b", "c"} {
		was.places.set(chat("on-"+box), place{box: box})
	}
	_, _ = was.Save(path, true)
	for _, list := range [][]string{{"b", "c"}, {"c", "b", "a"}, {"a"}} {
		f := named(t, list...)
		_, _ = f.Save(path, true)
		for _, box := range []string{"a", "b", "c"} {
			if got := f.lives("on-" + box); got != box {
				t.Errorf("list %v: the chat on %s is on %q", list, box, got)
			}
		}
	}
}

// An update: the next process runs beside the leaving one for a while. What each
// does with a chat, the other knows some seconds later, also what the leaving one
// did last.
func TestAnUpdateForgetsNothing(t *testing.T) {
	inWorld(t, "here a b", func(w *world) {
		path := filepath.Join(w.TempDir(), "peer-holds.json")
		saved := w.f.Keep(path)
		w.livesOn("s", "a")
		w.livesOn("late", "a")
		w.box("a").away(errSilent)
		time.Sleep(20 * minute)
		n := w.next()
		n.f.Keep(path)
		time.Sleep(16 * second)
		w.likes.Store("s", "")
		n.wants("a chat of the short cache whose box was silent before", n.ask("s", "body", short), "b", 0, 0)
		time.Sleep(2*saveEvery + second)
		w.wants("in the leaving process too", w.ask("s"), "b", 0, 0)
		w.livesOn("new", "b")
		if time.Sleep(2*saveEvery + second); n.home("new") != "b" { // only the file of b has changed
			t.Errorf("the next process has a chat that began in the leaving one on %q", n.home("new"))
		}
		w.likes.Store("late", "")
		w.wants("the last turn of the leaving process", w.ask("late", "body", short), "b", 0, 0)
		// The next one read the files just before that, and writes them just after.
		beside := strings.TrimSuffix(path, ".json") + "-b.json"
		was, _ := os.ReadFile(path)
		wasB, _ := os.ReadFile(beside)
		w.exit()
		time.Sleep(settles / 2)
		_ = os.WriteFile(path, was, 0o600)
		_ = os.WriteFile(beside, wasB, 0o600)
		<-saved
		time.Sleep(saveEvery + second)
		if n.home("late") != "b" {
			t.Errorf("the next process has the chat of that turn on %q", n.home("late"))
		}
	})
}

// On 2026-12-28 these files were written 235 times in ten minutes, and each time a Mac's disk
// wrote out all that it held, twice. Whoever starts after a crash still finds each chat on its
// box, and knows nearly to the minute how old its cache is.
func TestTheFilesAreLeftAloneWhileChatsOnlyGoOn(t *testing.T) {
	inWorld(t, "here a b", func(w *world) {
		path := filepath.Join(w.TempDir(), "peer-holds.json")
		w.f.Keep(path)
		w.livesOn("s", "a")
		time.Sleep(saveEvery + second)
		last, writes := onDisk(path), 0
		for range 10 * 60 {
			time.Sleep(second)
			w.f.places.touch(chat("s"), "a")
			if now := onDisk(path); !os.SameFile(last, now) {
				last, writes = now, writes+1
			}
		}
		if writes == 0 || writes > 10 {
			t.Errorf("a chat that goes on for ten minutes has its file written %d times", writes)
		}
		w.livesOn("new", "a")
		time.Sleep(saveEvery + second)
		crashed := named(t, "a", "b")
		_, _ = crashed.Save(path, false)
		if ago := time.Since(crashed.Places()["claude:s"].Used); crashed.lives("s") != "a" || crashed.lives("new") != "a" || ago > timesEvery+2*saveEvery {
			t.Errorf("after a crash one chat is on %q, answered %v ago, and the one that had just begun on %q", crashed.lives("s"), ago, crashed.lives("new"))
		}
	})
}

func onDisk(path string) os.FileInfo {
	file, _ := os.Stat(path)
	return file
}

// A restart of this machine, or an outage of its own, never counts against a box. An
// update takes seconds, and does. A turn that waits through either goes on at the
// moment at which its chat's cache is gone.
func TestASilenceGoesOnThroughAnUpdateAndNotThroughARestart(t *testing.T) {
	for _, c := range []struct {
		gap  time.Duration
		want State
	}{{10 * second, Gone}, {5 * minute, Trying}} {
		t.Run(fmt.Sprint("nobody looks for ", c.gap), func(t *testing.T) {
			inWorld(t, "here a b", func(w *world) {
				path := filepath.Join(w.TempDir(), "peer-holds.json")
				saved := w.f.Keep(path)
				w.livesOn("s", "a")
				at := time.Now()
				w.likes.Store("s", "")
				w.box("a").away(errSilent)
				time.Sleep(50 * minute)
				w.exit()
				<-saved
				time.Sleep(c.gap)
				n := w.next()
				n.f.Keep(path)
				waits := n.sends("s")
				time.Sleep(40 * second)
				if got := n.own[1].Silence().State(time.Now()); got != c.want {
					t.Errorf("the box is %q, want %q", got, c.want)
				}
				n.asksUntil("s", "b")
				if took := time.Since(at); took < 60*minute || took > 61*minute {
					t.Error("it went on after", took)
				}
				<-waits
			})
		})
	}
}

// A machine that starts with no network yet keeps each warm chat where it was:
// on its box, or on the account of its own daemon.
func TestARestartWithNoNetworkMovesNoChat(t *testing.T) {
	inWorld(t, "here a b", func(w *world) {
		path := filepath.Join(w.TempDir(), "peer-holds.json")
		saved := w.f.Keep(path)
		w.livesOn("s", "a")
		w.exit()
		<-saved
		own := time.Now()
		w.box("here").Used = func(_, session string) time.Time {
			return map[bool]time.Time{true: own}[session == "own"]
		}
		w.box("here").says(again("no network yet"))
		w.box("a").away(syscall.ENETUNREACH)
		w.box("b").away(syscall.ENETUNREACH)
		n := w.next()
		n.outside(syscall.ENETUNREACH)
		n.f.Keep(path)
		first, second := n.sends("s"), n.sends("own")
		time.Sleep(4 * minute)
		w.box("b").back()
		time.Sleep(minute)
		w.box("a").back()
		n.wants("the chat of a", <-first, "a", 5*minute, 5*minute+10*time.Second)
		w.box("here").says(nil)
		n.wants("the daemon's own", <-second, "here", 5*minute, 6*minute)
	})
}

// The other clock of a Mac stops while it sleeps. By that one a chat used before a night would still be warm in the
// morning, and a box that was silent when the lid closed would have been silent all night (PATCHES §54, §67). No story
// of internal/edge sees that, and made-up time has one clock.
func TestWhatIsKeptIsDatedOnTheWallClock(t *testing.T) {
	f, box := named(t, "a"), &Box{silence: &silence{err: errors.New("no answer")}}
	f.places.set(chat("s"), place{box: "a"})
	set, _ := f.places.find(chat("s"))
	f.places.touch(chat("s"), "a")
	touched, _ := f.places.find(chat("s"))
	box.count()
	for what, at := range map[string]time.Time{"a place": set.used, "one that is used again": touched.used, "a silence": box.counted.Since, "its last look": box.counted.Last} {
		if at.IsZero() || at != at.Round(0) {
			t.Errorf("%s carries the clock that stops: %v", what, at)
		}
	}
}

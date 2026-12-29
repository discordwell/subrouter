package relay

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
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

func onFile(t *testing.T, path string) map[string]hold {
	t.Helper()
	var held map[string]hold
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &held) != nil {
		t.Fatal(path, err)
	}
	return held
}

func chat(session string) placeKey { return placeKey{agent: "claude", session: session} }

// The files that a front leaves are those that the daemon before it kept, so
// that build can start on them, and the other way round.
func TestPlacesAreKeptWhereTheBuildBeforeLooks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peer-holds.json")
	beside := func(box string) string { return filepath.Join(filepath.Dir(path), "peer-holds-"+box+".json") }
	raw, _ := json.Marshal(map[string]hold{"claude:s": {Until: time.Now().Add(50 * time.Minute), Account: "x", Peer: "b", Targeted: true},
		"claude:cold": {Until: time.Now().Add(-time.Minute), Account: "x", Peer: "b"}})
	if err := os.WriteFile(beside("b"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	f := named(t, "a", "b")
	if _, err := f.Save(path, true); err != nil || f.lives("s") != "b" || f.Places()["claude:s"].Account != "x" || f.lives("cold") != "" {
		t.Fatal("what the build before kept is not found:", f.Places(), err)
	}
	f.places.set(chat("s"), place{box: "a", account: "y"})
	f.places.set(placeKey{agent: "claude", session: "s", subagent: "7"}, place{box: "b", account: "z"})
	f.places.set(placeKey{agent: "claude", session: "s", pin: "p"}, place{box: "b", account: "p"})
	f.places.set(chat("own"), place{box: ThisMachine, account: "m"})
	f.places.set(chat("haiku"), place{box: "b", account: "z", small: true})
	_, _ = f.Save(path, true)
	for file, want := range map[string]map[string]string{
		path:        {"claude:s": "y"},
		beside("b"): {"claude:s:agent-7": "z", "claude:haiku": "z"},
	} {
		got := onFile(t, file)
		for key, account := range want {
			if h := got[key]; h.Account != account || time.Until(h.Until) < 59*time.Minute || h.AnsweredAt.IsZero() || !h.Targeted {
				t.Errorf("%s: %s is %+v", filepath.Base(file), key, h)
			}
		}
		if len(got) != len(want) {
			t.Errorf("%s holds %v, want %v", filepath.Base(file), got, want)
		}
	}
	// A chat that only ever used a small model still goes where such a turn takes it.
	after := named(t, "a", "b")
	_, _ = after.Save(path, true)
	after.places.set(chat("haiku"), place{box: "a", small: true})
	if after.lives("haiku") != "a" {
		t.Error("after a restart a chat on a small model stays on b, with each turn answered by a")
	}
	// A torn file costs what stood in it and nothing else.
	_ = os.WriteFile(beside("b"), []byte(`{"claude:`), 0o600)
	next := named(t, "a", "b")
	if _, err := next.Save(path, true); err == nil || next.lives("s") != "a" {
		t.Error("a torn file beside it:", next.Places(), err)
	}
	if len(onFile(t, beside("b"))) != 0 {
		t.Error("it stays torn")
	}
}

// Whatever the order in which two fronts note chats and save, both end with the
// later use of each chat, and then nobody writes any more.
func TestTwoFrontsAgreeInEveryOrder(t *testing.T) {
	const steps = 5
	var orders func(order, left []int)
	tried := 0
	orders = func(order, left []int) {
		if len(left) > 0 {
			for i := range left {
				orders(append(slices.Clone(order), left[i]), append(slices.Clone(left[:i]), left[i+1:]...))
			}
			return
		}
		tried++
		synctest.Test(t, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "peer-holds.json")
			older, next := named(t, "a", "b", "c"), named(t, "a", "b", "c")
			later := map[string]string{}
			note := func(f *Front, session, box string) func() {
				return func() { f.places.set(chat(session), place{box: box}); later[session] = box }
			}
			save := func(f *Front) func() { return func() { _, _ = f.Save(path, true) } }
			for _, step := range order {
				[steps]func(){note(older, "s", "a"), note(next, "s", "b"), note(older, "s", "c"), save(older), save(next)}[step]()
				time.Sleep(time.Second)
			}
			save(older)() // it ends
			for range 2 {
				save(next)()
			}
			for session, box := range later {
				if next.lives(session) != box {
					t.Errorf("in the order %v the next front has %s on %q, want %q", order, session, next.lives(session), box)
				}
			}
			save(older)()
			if wrote, err := next.Save(path, true); wrote || err != nil || fmt.Sprint(older.places.warm()) != fmt.Sprint(next.places.warm()) {
				t.Errorf("in the order %v they do not agree: %v and %v (%v)", order, older.Places(), next.Places(), err)
			}
		})
	}
	orders(nil, []int{0, 1, 2, 3, 4})
	if tried != 120 {
		t.Error(tried, "orders")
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
		w.livesOn("last", "b")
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
		for _, session := range []string{"late", "last"} {
			if n.home(session) != "b" {
				t.Errorf("the next process has the chat %s on %q", session, n.home(session))
			}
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

// The other clock of a Mac stops while it sleeps, so a chat used before a night
// would still read as warm in the morning (PATCHES §54).
func TestAPlaceIsDatedOnTheWallClock(t *testing.T) {
	f := named(t, "a")
	f.places.set(chat("s"), place{box: "a"})
	set, _ := f.places.find(chat("s"))
	f.places.touch(chat("s"), "a")
	touched, _ := f.places.find(chat("s"))
	for _, at := range []place{set, touched} {
		if at.used != at.used.Round(0) {
			t.Error("it carries the clock that stops:", at.used)
		}
	}
}

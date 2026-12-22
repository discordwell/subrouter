package relay

import (
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func named(names ...string) *Front {
	var boxes []*Box
	for _, name := range names {
		boxes = append(boxes, &Box{Name: name})
	}
	return NewFront(func() []*Box { return boxes }, slog.New(slog.DiscardHandler))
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

// The files that a front leaves are those that the daemon before it kept, so
// that build can start on them, and the other way round. Two fronts that run
// side by side during an update do not undo each other's.
func TestPlacesAreKeptWhereTheBuildBeforeLooks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peer-holds.json")
	second := filepath.Join(filepath.Dir(path), "peer-holds-b.json")
	// What the build before wrote: s is on b, and used 10 minutes ago.
	raw, _ := json.Marshal(map[string]hold{"claude:s": {Until: time.Now().Add(50 * time.Minute), Account: "x", Peer: "b", Targeted: true}})
	if err := os.WriteFile(second, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	older, next := named("a", "b"), named("a", "b")
	older.Save(path)
	next.Save(path)
	if next.at(ofS) != "b" {
		t.Fatal("the place that the build before kept is not found")
	}
	// The next one moves s to a and places a subagent. The older one, on its way
	// out, answers one more chat, and saves last.
	next.places.set(ofS, "a", "y", false)
	next.places.set(placeKey{agent: "claude", session: "s", subagent: "7"}, "b", "z", false)
	next.places.set(placeKey{agent: "claude", session: "s", pin: "p"}, "b", "p", false)
	next.Save(path)
	older.places.set(placeKey{agent: "claude", session: "late"}, "b", "x", false)
	older.Save(path)
	for file, want := range map[string]map[string]string{
		path:   {"claude:s": "y"},
		second: {"claude:late": "x", "claude:s:agent-7": "z"},
	} {
		got := onFile(t, file)
		for key, account := range want {
			if h := got[key]; h.Account != account || time.Until(h.Until) < 59*time.Minute {
				t.Errorf("%s: %s is %+v", filepath.Base(file), key, h)
			}
		}
		if len(got) != len(want) {
			t.Errorf("%s holds %v, want %v", filepath.Base(file), got, want)
		}
	}
	if next.Save(path); next.at(placeKey{agent: "claude", session: "late"}) != "b" {
		t.Error("the next front does not know what the leaving one placed")
	}
	before, _ := os.Stat(path)
	for range 3 {
		older.Save(path)
		next.Save(path)
	}
	if after, _ := os.Stat(path); !os.SameFile(before, after) {
		t.Error("two fronts that agree go on writing")
	}
}

// The first box is taken off the list while the daemon is down, or the order
// changes. Each chat still goes to the box that has it.
func TestAPlaceBelongsToABoxAndNotToARank(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peer-holds.json")
	was := named("a", "b", "c")
	for _, box := range []string{"a", "b", "c"} {
		was.places.set(placeKey{agent: "claude", session: "on-" + box}, box, "", false)
	}
	was.Save(path)
	for _, list := range [][]string{{"b", "c"}, {"c", "b", "a"}} {
		f := named(list...)
		f.Save(path)
		for _, box := range list {
			if got := f.at(placeKey{agent: "claude", session: "on-" + box}); got != box && box != "a" {
				t.Errorf("list %v: the chat on %s is sent to %q", list, box, got)
			}
		}
	}
}

// A machine that restarts with no network yet keeps each warm chat where it
// was: on its box, or on the account of its own daemon, which reaches no
// provider for the moment (the owner, 2026-10-09).
func TestARestartWithNoNetworkMovesNoChat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peer-holds.json")
	a := newFakeBox(t, "a")
	here := hereDaemon(says("here"))
	here.Used = func(agent, session string) time.Time {
		if session == "own" {
			return time.Now().Add(-time.Minute)
		}
		return time.Time{}
	}
	before, at := newFront(t, here, a.Box)
	before.places.set(ofS, "a", "", false)
	ask(t, at, "s")
	before.Save(path)

	here.Here, a.reply = again("no network yet"), again("no network yet")
	f, _ := newFront(t, here, a.Box)
	f.Save(path)
	srv := httptest.NewServer(f)
	defer srv.Close()
	time.AfterFunc(300*time.Millisecond, func() { a.say(nil) })
	if _, got := ask(t, srv.URL, "s"); got != "a" {
		t.Errorf("the chat of box a is answered by %q", got)
	}
	f.Wait = 300 * time.Millisecond
	if code, _ := ask(t, srv.URL, "own"); code == 200 || f.at(placeKey{agent: "claude", session: "own"}) != "" {
		t.Error("the daemon's own chat went to the box:", code)
	}
}

// The other clock of a Mac stops while it sleeps, so a chat used before a night
// would still read as warm in the morning (PATCHES §54).
func TestAPlaceIsDatedOnTheWallClock(t *testing.T) {
	f := named("a")
	f.places.set(ofS, "a", "", false)
	f.places.touch(ofS, "a")
	if at, _ := f.places.find(ofS); at.used != at.used.Round(0) {
		t.Error("it carries the clock that stops:", at.used)
	}
}

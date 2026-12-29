package relay

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// warned is how many warnings of this front stand in the log.
func (w *world) warned() int { return strings.Count(w.logged(), "level=WARN") }

// stands fails the test unless box is spoken of as want. One that is down is said to be
// silent since a time.
func (w *world) stands(when string, box *Box, want State) {
	w.Helper()
	s, now := box.Silence(), time.Now()
	words := s.Words(now)
	dated := strings.Contains(words, s.Since.Local().Format("15:04"))
	if got := s.State(now); got != want || (words == "") != (want == Answers) || dated != (want == Down || want == Gone) {
		w.Fatalf("%s: it is %q, want %q, and the words are %q", when, got, want, words)
	}
}

// A person reads the hour of their own clock.
func TestAnHourIsSaidAsAClockHereShowsIt(t *testing.T) {
	defer func(was *time.Location) { time.Local = was }(time.Local)
	time.Local = time.FixedZone("here", -5*60*60)
	now := time.Date(2026, 12, 26, 1, 30, 0, 0, time.UTC)
	for at, want := range map[time.Time]string{now.Add(-10 * time.Minute): "20:20", now.Add(-30 * time.Hour): "Thu 24 Dec 14:30", now.Add(64 * time.Hour): "Mon 28 Dec 12:30"} {
		if got := Clock(at, now); got != want {
			t.Errorf("%v is said to be %q, want %q", at, got, want)
		}
	}
}

// How a box is spoken of while it is away: calmly at first, once in the log when it
// lasts, and not at all when this machine has no connection itself.
func TestHowABoxIsSpokenOf(t *testing.T) {
	inWorld(t, "here a b", func(w *world) {
		a := w.box("a")
		for i := range 40 {
			w.livesOn("s"+strconv.Itoa(i), "a")
		}
		w.stands("before", a.Box, Answers)

		a.away(syscall.ECONNREFUSED)
		time.Sleep(10 * second)
		for i := range 40 {
			w.sends("s" + strconv.Itoa(i))
		}
		time.Sleep(10 * second)
		w.stands("away for some seconds", a.Box, Trying)
		a.back()
		time.Sleep(10 * second)
		w.stands("back", a.Box, Answers)
		if w.warned() != 0 {
			w.Fatal("a silence of some seconds with 40 turns is worth no warning:", w.logged())
		}

		a.away(errSilent)
		w.sends("s1")
		time.Sleep(2 * lasts)
		w.stands("away for longer", a.Box, Down)
		offline := func(while State) { // what was counted before that says nothing of now
			w.outside(syscall.ENETUNREACH)
			w.box("b").away(syscall.ENETUNREACH)
			time.Sleep(2 * unwatched)
			w.stands("this machine is offline while it is "+string(while), a.Box, Offline)
			w.outside(nil)
			w.box("b").back()
		}
		offline(Down)
		time.Sleep(goneAfter + lasts)
		w.stands("away for a quarter of an hour", a.Box, Gone)
		if got := w.ask("s1"); got.code != 503 || !strings.Contains(got.text, "the box that has this session cannot be reached: "+a.Silence().Words(time.Now())) || got.took < w.f.Wait {
			t.Error("its agent is not told since when:", got)
		}
		offline(Gone)
		if w.warned() != 1 {
			w.Fatal("one silence that lasts is one warning:", w.logged())
		}
		a.back()
		time.Sleep(10 * second)

		w.outside(syscall.ENETUNREACH)
		a.away(errSilent)
		w.box("b").away(errSilent)
		w.sends("s1")
		time.Sleep(2 * goneAfter)
		w.stands("this machine is offline", a.Box, Offline)
		if w.warned() != 1 {
			w.Fatal("a box was blamed for this machine's outage:", w.logged())
		}
	})
}

// A box that takes no new connection and still talks on the open ones is there.
func TestABoxThatStillTalksIsNotGone(t *testing.T) {
	inWorld(t, "here a", func(w *world) {
		a := w.box("a")
		a.says(func(rw http.ResponseWriter, r *http.Request) {
			for range 2 * goneAfter / second {
				_, _ = io.WriteString(rw, ".")
				_ = http.NewResponseController(rw).Flush()
				time.Sleep(second)
			}
		})
		var all []<-chan answer
		for i := range 3 * warmConnections { // so that no open one is left for a look
			w.likes.Store("s"+strconv.Itoa(i), "a")
			all = append(all, w.sends("s"+strconv.Itoa(i)))
		}
		a.meets(syscall.ECONNREFUSED)
		time.Sleep(goneAfter + 2*lasts)
		w.stands("in the middle of its answers", a.Box, Trying)
		for _, got := range all {
			<-got
		}
	})
}

// Each of these called a box down, or lost its words, on 2026-12-24 in a sketch.
func TestABoxIsNotBlamedForWhatIsOver(t *testing.T) {
	inWorld(t, "here a", func(w *world) {
		path := filepath.Join(t.TempDir(), "places.json")
		w.f.Keep(path)
		w.livesOn("s", "a")
		w.box("a").away(errSilent)
		w.sends("s")
		time.Sleep(3 * minute)
		w.exit() // an update during a silence, which ends with it
		w.box("a").back()
		n := w.next()
		n.f.Keep(path)
		time.Sleep(3 * 60 * minute)
		n.box("a").away(syscall.ECONNREFUSED)
		n.sends("s")
		time.Sleep(5 * second)
		n.stands("one lost packet three hours after an update", n.own[1], Trying)
		if s := n.own[1].Silence(); time.Since(s.Heard) > 2*warmEvery {
			w.Fatal("the box answered all the time, and is said to have done so last at", s.Heard)
		}
	})
	for i := range 40 {
		back := 20*minute + time.Duration(i)*777*time.Millisecond
		inWorld(t, "here a b", func(w *world) { // this machine's own outage ends for all at once
			w.livesOn("s", "a")
			w.outside(syscall.ENETUNREACH)
			w.box("a").away(errSilent)
			w.box("b").away(errSilent)
			w.sends("s")
			time.Sleep(back)
			w.outside(nil)
			w.box("a").back()
			w.box("b").back()
			time.Sleep(minute)
			if w.warned() != 0 {
				w.Fatal("a box was blamed when this machine came back:", w.logged())
			}
		})
		inWorld(t, "a", func(w *world) { // the box comes back while a turn is refused
			w.f.Elsewhere = func(context.Context) error { return nil }
			w.livesOn("s", "a")
			a := w.box("a")
			a.away(errSilent)
			w.sends("s")
			time.Sleep(back)
			since := a.Silence().Since.Local().Format("15:04")
			waits := w.sends("s")
			time.Sleep(400 * time.Millisecond)
			a.back()
			if got := <-waits; got.code != 200 && !strings.Contains(got.text, since) {
				w.Fatal("the refusal does not say since when:", got)
			}
		})
	}
}

package relay

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/session"
)

// What happens to a turn that waits: another process takes over, this one drains,
// its client leaves, or its time is up.
func TestAWaitEnds(t *testing.T) {
	for name, c := range map[string]struct {
		do     func(w *world)
		says   string
		within time.Duration // of what was done after 3 minutes
	}{
		"another process has taken over": {func(w *world) { close(w.leaving) }, "restarting", 0},
		"this process drains":            {func(w *world) { w.draining.Store(true) }, "draining", longestPause},
		"its time is up":                 {func(w *world) {}, "cannot be reached", 5 * minute},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, "here a", func(w *world) {
				w.livesOn("s", "a")
				w.box("a").away(syscall.ECONNREFUSED)
				waits := w.sends("s")
				time.Sleep(3 * minute)
				if w.f.Room.Waiting() != 1 {
					t.Error("nobody waits")
				}
				at := time.Now()
				c.do(w)
				if got := <-waits; got.code < 502 || !strings.Contains(got.text, c.says) || time.Since(at) > c.within || got.head.Get("Retry-After") == "" {
					t.Errorf("after %v: %v %v", time.Since(at), got, got.head)
				}
				if w.f.Room.Waiting() != 0 {
					t.Error("it still counts as waiting")
				}
			})
		})
	}
}

// A turn that comes while this process drains reads what the daemon here says of
// it, and one that a box has just told to wait does not begin to.
func TestADrainBeginsNoWait(t *testing.T) {
	inWorld(t, "here a", func(w *world) {
		w.draining.Store(true)
		w.box("here").says(refuses(ReasonDraining))
		w.box("a").says(refuses(ReasonExhausted))
		if got := w.ask("s"); got.code != 503 || got.text != "refused: "+ReasonDraining || got.took > 0 {
			t.Error(got)
		}
	})
}

// A client that gives up gives its place back, however many do.
func TestThereIsRoomForSoManyWaits(t *testing.T) {
	inWorld(t, "here a", func(w *world) {
		w.livesOn("s", "a")
		w.box("a").away(syscall.ECONNREFUSED)
		const places = 5
		fill := func() {
			t.Helper()
			ctx, leave := context.WithCancel(w.Context())
			for range places {
				go func() {
					if response, err := w.client.Do(w.request(ctx, "s")); err == nil {
						response.Body.Close()
						t.Error("there was no room for one of", places)
					}
				}()
			}
			time.Sleep(3 * second)
			if got := w.ask("s"); got.code != 503 || got.took > 0 {
				t.Errorf("one more than %d: %v", places, got)
			}
			leave()
			synctest.Wait()
		}
		w.f.Room.Turns = places
		fill()
		fill()
		w.f.Room.Turns, w.f.Room.Bytes = 2*places, places*int64(len(`{"model":"m"}`))
		fill()
		w.box("a").back()
		w.wants("after all that", w.ask("s"), "a", 0, lookEvery+second)
	})
}

// An answer may stream for an hour. Its turn waits no longer once that has begun,
// and its body is not kept.
func TestATurnWaitsOnlyUntilItsAnswerBegins(t *testing.T) {
	for _, box := range []string{"here", "a"} {
		inWorld(t, "here a", func(w *world) {
			w.livesOn("s", box)
			w.box(box).says(again("dns"))
			waits := w.sends("s")
			var body atomic.Pointer[session.Body]
			w.box(box).says(func(rw http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				_, _ = io.WriteString(rw, "it begins")
				_ = http.NewResponseController(rw).Flush()
				if box == "here" {
					body.Store(turnFrom(r.Context()).body)
				}
				time.Sleep(90 * minute)
				_, _ = io.WriteString(rw, ", and ends")
			})
			time.Sleep(minute)
			if w.f.Room.Waiting() != 0 || !strings.Contains(w.logged(), "outcome=answered") {
				t.Error("it counts as waiting while its answer runs")
			}
			if box == "here" {
				if _, err := body.Load().Bytes(); err == nil {
					t.Error("its body is kept while its answer runs")
				}
			}
			if got := <-waits; got.code != 200 || got.text != "it begins, and ends" {
				t.Error(got)
			}
			if w.home("s") != box {
				t.Error("a chat is warm from the end of its answer, and this one is not")
			}
			time.Sleep(61 * minute)
			if w.home("s") != "" {
				t.Error("an hour later it still counts as warm")
			}
		})
	}
}

// A box that knows when its account is free again says so, and the turn is sent then
// and not before. A megabyte went out six times for a rest of half a minute
// (2026-12-26). One that does not say is asked again as ever.
func TestAWaitLastsForAsLongAsTheBoxSays(t *testing.T) {
	for _, boxes := range []string{"here a", "a"} {
		inWorld(t, boxes, func(w *world) {
			w.livesOn("s", "a")
			a, ends, tries := w.box("a"), time.Now().Add(40*second), 0
			a.says(func(rw http.ResponseWriter, r *http.Request) {
				if tries++; time.Now().Before(ends) {
					rw.Header().Set(AgainInHeader, time.Until(ends).String())
					again(ReasonPaused)(rw, r)
					return
				}
				_, _ = io.WriteString(rw, "a")
			})
			if w.wants("a turn", w.ask("s"), "a", 40*second, 41*second); tries != 2 {
				t.Error("it was sent", tries, "times")
			}
		})
	}
}

// Two boxes rest, each for its own time. A chat that may go anywhere is sent as soon as
// the first of them has rested.
func TestAWaitEndsWithTheFirstBoxThatHasRested(t *testing.T) {
	inWorld(t, "a b", func(w *world) {
		for name, rests := range map[string]time.Duration{"a": 50 * second, "b": 20 * second} {
			box, ends := w.box(name), time.Now().Add(rests)
			box.says(func(rw http.ResponseWriter, r *http.Request) {
				if time.Now().Before(ends) {
					rw.Header().Set(AgainInHeader, time.Until(ends).String())
					again(ReasonPaused)(rw, r)
					return
				}
				_, _ = io.WriteString(rw, name)
			})
		}
		w.wants("a new chat", w.ask("s"), "b", 20*second, 21*second)
	})
}

// One box rests for a while, and the other restarts and can't say for how long. That is
// over in a moment, so nobody waits for the first one's time.
func TestABoxThatNamesNoTimeIsAskedSoon(t *testing.T) {
	inWorld(t, "a b", func(w *world) {
		w.box("a").says(func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set(AgainInHeader, "50s")
			again(ReasonPaused)(rw, r)
		})
		w.box("b").says(again("leaving"))
		time.AfterFunc(2*second, func() { w.box("b").says(nil) })
		w.wants("a new chat", w.ask("s"), "b", 2*second, 6*second)
	})
}

// The box of a chat has said nothing for so long that it counts as gone. A turn of the chat
// still waits, and in the end its agent reads since when.
func TestARefusalSaysSinceWhenTheBoxIsGone(t *testing.T) {
	inWorld(t, "here a", func(w *world) {
		w.livesOn("s", "a")
		w.box("a").away(errSilent)
		w.sends("s")
		time.Sleep(20 * minute)
		if got := w.ask("s"); got.code != 503 || !strings.Contains(got.text, "the box that has this session cannot be reached: no answer since") || got.took < w.f.Wait {
			t.Error(got)
		}
	})
}

// A box moves to another address while a turn waits for it.
func TestATurnThatWaitsHearsOfANewAddress(t *testing.T) {
	inWorld(t, "a b", func(w *world) {
		w.livesOn("s", "a")
		a := w.box("a")
		a.away(syscall.ECONNREFUSED)
		waits := w.sends("s")
		time.Sleep(minute)
		moved, err := NewBox(a.at, pinnedTo)
		if err != nil {
			t.Fatal(err)
		}
		moved.dialTCP = func(ctx context.Context, network, address string) (net.Conn, error) {
			a.back() // it answers there, and only there
			defer a.meets(syscall.ECONNREFUSED)
			return a.dialTCP(ctx, network, address)
		}
		now := append([]*Box{moved}, w.own[1:]...)
		w.moved.Store(&now)
		w.wants("the turn", <-waits, "a", minute, 2*minute)
	})
}

// The daemon here can want a turn first, though its chat lives on a box: the chat has
// no cache for its model there, or the daemon passes its turns on to where that is. In
// the second case the chat still waits for its cache.
func TestATurnStartsWhereTheDaemonHereSays(t *testing.T) {
	inWorld(t, "here a b", func(w *world) {
		w.livesOn("s", "a")
		w.from = ViaHere
		w.box("here").says(func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set(peerHeader, "a")
			_, _ = io.WriteString(rw, "passed on")
		})
		w.wants("one that is passed on", w.ask("s"), "passed on", 0, 0)
		if w.home("s") != "a" {
			t.Error("the chat lives on", w.home("s"))
		}
		w.box("here").says(again("peer_silent"))
		time.AfterFunc(50*second, func() { w.box("here").says(nil) })
		w.wants("one that can't be passed on yet", w.ask("s"), "a", 50*second, 81*second)
		w.livesOn("t", "a")
		w.likes.Store("t", "")
		w.from = Anew
		w.wants("one that is free", w.ask("t"), "here", 0, 0)
	})
}

// Tries come less and less often, also at a box that answers each look and that
// no turn gets through to.
func TestTriesGrowApart(t *testing.T) {
	inWorld(t, "here a", func(w *world) {
		w.livesOn("s", "a")
		a := w.box("a")
		var tries int
		a.says(func(rw http.ResponseWriter, r *http.Request) { tries++; again("dns")(rw, r) })
		if w.ask("s"); tries > int(w.f.Wait/(10*second)) {
			t.Errorf("%d tries in %v", tries, w.f.Wait)
		}
	})
	inWorld(t, "here a", func(w *world) {
		w.livesOn("s", "a")
		a := w.box("a")
		dial, before := a.dialTCP, a.dialed()
		a.dialTCP = func(ctx context.Context, network, address string) (net.Conn, error) {
			if a.dialed()%2 == 0 { // the turn's own, and the next one is a look's
				a.meets(syscall.ECONNREFUSED)
				defer a.meets(nil)
			}
			return dial(ctx, network, address)
		}
		a.closes = true
		a.cut(syscall.ECONNRESET)
		if w.ask("s"); a.dialed()-before > int(w.f.Wait/(2*second)) {
			t.Errorf("%d new connections in %v for one turn", a.dialed()-before, w.f.Wait)
		}
	})
}

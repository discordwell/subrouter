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

// A client that gives up gives its place back, however many do. Each of these
// numbers is a promise (PATCHES §58).
func TestThereIsRoomForSoManyWaits(t *testing.T) {
	inWorld(t, "here a", func(w *world) {
		w.livesOn("s", "a")
		w.box("a").away(syscall.ECONNREFUSED)
		full := func(turns int, headers ...string) (leave func()) {
			t.Helper()
			ctx, leave := context.WithCancel(w.Context())
			for range turns {
				go func() {
					if response, err := w.client.Do(w.request(ctx, "s", headers...)); err == nil {
						response.Body.Close()
						t.Error("there was no room for one of", turns)
					}
				}()
			}
			time.Sleep(3 * second)
			if got := w.ask("s"); got.code != 503 || got.took > 0 {
				t.Errorf("one more than %d: %v", turns, got)
			}
			return leave
		}
		for range 3 {
			full(256)()
			synctest.Wait()
			if n := w.f.Room.Waiting(); n != 0 {
				t.Fatal(n, "places are lost")
			}
		}
		w.f.Room.Bytes = 10 * int64(len(`{"model":"m"}`))
		full(10)()
		synctest.Wait()
		w.box("a").back()
		w.wants("after all that", w.ask("s"), "a", 0, 6*second)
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

// Tries come less and less often, also at a box that answers each look and that
// no turn gets through to.
func TestTriesGrowApart(t *testing.T) {
	inWorld(t, "here a", func(w *world) {
		w.livesOn("s", "a")
		a := w.box("a")
		var tries int
		a.says(func(rw http.ResponseWriter, r *http.Request) { tries++; again("dns")(rw, r) })
		w.ask("s")
		if tries < 18 || tries > 36 {
			t.Errorf("%d tries in 8 minutes, want one every 15 to 30 seconds in the end", tries)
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
		w.ask("s")
		if n := a.dialed() - before; n > 200 {
			t.Errorf("%d new connections in 8 minutes for one turn", n)
		}
	})
}

package relay

import (
	"context"
	"fmt"
	"net/http"
	"syscall"
	"testing"
	"time"
)

// A question of the daemon here to another box. On 2026-12-27 a box that took more than three
// seconds had not answered as far as the laptop went, and new chats went to a login with
// nothing left. And a gateway can refuse new connections for minutes and let open ones pass
// (2026-11-19).
func TestAQuestionWaitsForASlowBoxAndNotForASilentOne(t *testing.T) {
	answers := func(after time.Duration) http.HandlerFunc {
		return func(rw http.ResponseWriter, r *http.Request) {
			time.Sleep(after)
			fmt.Fprint(rw, "yes")
		}
	}
	for name, c := range map[string]struct {
		before    func(b *fakeBox)
		says      http.HandlerFunc
		silent    bool
		low, high time.Duration
	}{
		"a box that is there":                               {says: answers(0)},
		"one that takes 40 seconds":                         {says: answers(40 * second), low: 40 * second, high: 40 * second},
		"one that new connections do not reach":             {says: answers(0), before: func(b *fakeBox) { b.meets(syscall.ECONNREFUSED) }},
		"one that is slow and that new ones do not reach":   {says: answers(20 * second), before: func(b *fakeBox) { b.meets(errSilent) }, low: 20 * second, high: 20 * second},
		"one whose open connections are dead":               {says: answers(0), before: func(b *fakeBox) { b.cut(nil) }, low: askBeside, high: askBeside},
		"one that refuses every connection":                 {says: answers(0), before: func(b *fakeBox) { b.away(syscall.ECONNREFUSED) }, silent: true, high: second},
		"one that is off":                                   {says: answers(0), before: func(b *fakeBox) { b.away(errSilent) }, silent: true, low: quietAfter, high: 15 * second},
		"one that takes connections and never says a word":  {says: answers(0), before: func(b *fakeBox) { b.away(errTakes) }, silent: true, low: quietAfter, high: 15 * second},
		"one whose process leaves, and the next takes over": {says: func(rw http.ResponseWriter, r *http.Request) { draining(rw, r) }, high: 0},
	} {
		t.Run(name, func(t *testing.T) {
			inOneWorld(t, "here a", nil, func(w *world) {
				b := w.box("a")
				b.says(c.says)
				if c.before != nil {
					c.before(b)
				}
				at := time.Now()
				ctx, cancel := context.WithTimeout(w.Context(), minute)
				defer cancel()
				got, err := w.f.Ask(ctx, b.Box, "/a-question", []byte("{}"))
				took := time.Since(at)
				if silent := err != nil; silent != c.silent || took < c.low || took > c.high {
					t.Errorf("after %v: %v, %v; want silence %v after %v to %v", took, got, err, c.silent, c.low, c.high)
				}
				if err == nil && string(got.Body) != "yes" {
					t.Errorf("the answer is %d %q", got.Status, got.Body)
				}
			})
		})
	}
}

// draining is a process that leaves for whoever asks on a connection that was open before, and
// the one after it for a new connection.
func draining(rw http.ResponseWriter, r *http.Request) {
	if r.Close {
		fmt.Fprint(rw, "yes")
		return
	}
	refuses(ReasonDraining)(rw, r)
}

// Whoever has waited long enough goes on, and the connection that it asked on stays: at a
// gateway that takes no new ones there may be no other.
func TestAQuestionGivenUpClosesNoConnection(t *testing.T) {
	inOneWorld(t, "here a", nil, func(w *world) {
		b := w.box("a")
		b.says(func(rw http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/a-question" {
				time.Sleep(20 * second)
			}
			fmt.Fprint(rw, "a")
		})
		b.meets(syscall.ECONNREFUSED)
		for range 2 * warmConnections {
			ctx, cancel := context.WithTimeout(w.Context(), 2*second)
			if _, err := w.f.Ask(ctx, b.Box, "/a-question", nil); ctx.Err() == nil {
				t.Fatalf("calibration: the box is not slow: %v", err)
			}
			cancel()
			time.Sleep(30 * second)
		}
		w.livesOn("s", "a") // over a connection of before
	})
}

package relay

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// A question of the daemon here to another box. On 2026-12-27 a box that took more than three
// seconds had not answered as far as the laptop went, and new chats went to a login with
// nothing left. And a gateway can refuse new connections for minutes and let open ones pass
// (2026-11-19).
// Only here: how the daemon asks the others about each new chat (Front.askTwice), and that a process that leaves gives no answer (Box.try).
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

// A turn asks a silent box again as soon as that is Back, and a process that ends ends each wait. So the turns that waited then asked a
// box that is off without a pause, until they had all memory (internal/proxy askBoxes, met in the worlds two-boxes on 2026-12-29).
func TestNoSilentBoxIsBackBecauseThisProcessEnds(t *testing.T) {
	inOneWorld(t, "here a", nil, func(w *world) {
		b := w.box("a")
		b.away(errSilent)
		if _, err := w.f.Ask(w.Context(), b.Box, "/a-question", []byte("{}")); err == nil || b.Back() == nil {
			t.Fatalf("a box that is off: %v, and nobody waits for it", err)
		}
		w.exit()
		if b.Back() != nil {
			t.Error("it is back, though it is off")
		}
	})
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
// Only here: a question runs on its own clock, and not on that of the turn that asks it.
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

// The answer to a question names the process that gave it, as a turn's does. The next turn may go out on that connection
// just as it dies, and is sent again only once that process has said that it never came.
func TestATurnThatIsLostBehindAQuestionIsSentAgain(t *testing.T) {
	inWorld(t, "a", func(w *world) {
		w.livesOn("s", "a")
		a := w.box("a")
		a.transport.CloseIdleConnections() // the box has said nothing else on the next one
		if _, err := w.f.Ask(w.Context(), a.Box, "/a-question", nil); err != nil {
			t.Fatal(err)
		}
		a.cut(nil)
		w.wants("the turn", w.ask("s"), "a", askAfter, askAfter)
	})
}

// The daemon reads pages of a box over the connections that turns go on. A page crosses
// packed, however long it is. One that somebody no longer waits for costs no turn its
// connection: a gateway may refuse new ones just then (2026-11-19).
// Only here: a page that is longer than its reader takes is an error, and not the first half of it.
func TestAPageOfABoxCostsNoTurnItsConnection(t *testing.T) {
	inWorld(t, "a", func(w *world) {
		w.livesOn("s", "a")
		a, page := w.box("a"), strings.Repeat("[an account]", 100_000)
		var packed atomic.Int64
		a.says(func(rw http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/a/page" {
				_, _ = io.WriteString(rw, "a")
				return
			}
			var text bytes.Buffer
			if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
				rw.Header().Set("Content-Encoding", "gzip")
				zip := gzip.NewWriter(&text)
				_, _ = io.WriteString(zip, page)
				_ = zip.Close()
				packed.Add(1)
			}
			_, _ = rw.Write(text.Bytes()[:100])
			_ = http.NewResponseController(rw).Flush()
			time.Sleep(10 * second) // a slow line
			_, _ = rw.Write(text.Bytes()[100:])
		})
		read := func(patience time.Duration, max int) (string, error) {
			ctx, cancel := context.WithTimeout(w.Context(), patience)
			defer cancel()
			answer, err := a.Page(ctx, "/a/page", int64(max))
			if err != nil {
				return "", err
			}
			return string(answer.Body), nil
		}
		if got, err := read(minute, len(page)); got != page || err != nil || packed.Load() != 1 {
			t.Errorf("a page of %d bytes came as %d (%v), packed %d times", len(page), len(got), err, packed.Load())
		}
		if _, err := read(minute, len(page)-1); err == nil || !strings.Contains(err.Error(), "longer than") {
			t.Error("a page that is too long:", err)
		}
		time.Sleep(rewarmAfter + second)
		a.meets(syscall.ECONNREFUSED)
		at, left := time.Now(), make(chan error)
		for range warmConnections {
			go func() { _, err := read(3*second, len(page)); left <- err }()
		}
		waited := 0
		for range warmConnections {
			switch err := <-left; {
			case errors.Is(err, context.DeadlineExceeded) && time.Since(at) == 3*second:
				waited++
			case !errors.Is(err, syscall.ECONNREFUSED): // it found all open connections taken: there are four at most
				t.Errorf("whoever waits for three seconds left after %v: %v", time.Since(at), err)
			}
		}
		if waited == 0 {
			t.Error("nobody found an open connection")
		}
		time.Sleep(10 * second)
		w.wants("a turn after the pages that nobody waited for", w.ask("s"), "a", 0, 0)
	})
}

// A claim takes minutes, and nothing between here and the box gives it up. Its connection
// ends with it.
// Only here: a command brings the token of this machine (Box.Command).
func TestACommandHasTheTimeThatItsAnswerTakes(t *testing.T) {
	inWorld(t, "a", func(w *world) {
		a := w.box("a")
		a.says(func(rw http.ResponseWriter, r *http.Request) {
			time.Sleep(20 * minute)
			_, _ = io.WriteString(rw, r.Method+r.URL.RequestURI()+r.Header.Get("Authorization")+r.Header.Get("Connection"))
		})
		answer, err := a.Command(w.Context(), http.MethodPost, "/claim?dry=1", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer answer.Body.Close()
		if said, _ := io.ReadAll(answer.Body); string(said) != "POST/claim?dry=1Bearer tokclose" {
			t.Errorf("the box got %q", said)
		}
	})
}

// config.json names an IP without a port.
// Only here: which addresses NewBox takes at all, with the test of plain http.
func TestANearAddressHasThePortOfTheAddress(t *testing.T) {
	for _, c := range []struct{ address, near, want string }{
		{"https://203.0.113.10:31416", "100.64.0.7", "100.64.0.7:31416"},
		{"https://203.0.113.11", "fd7a:115c:a1e0::9", "[fd7a:115c:a1e0::9]:443"},
		{"http://127.0.0.1", "100.64.0.7", "100.64.0.7:80"},
	} {
		b, err := NewBox(At{Address: c.address, Near: c.near, OnTailnet: func() bool { return true }}, pinnedTo)
		if err != nil {
			t.Fatal(err)
		}
		var dialed []string
		b.dialTCP = func(_ context.Context, _, address string) (net.Conn, error) {
			dialed = append(dialed, address)
			return nil, syscall.ECONNREFUSED
		}
		if _, err := b.Page(t.Context(), "/", 1); err == nil || dialed[0] != c.want {
			t.Errorf("%s with %s was dialed at %q, want %q first", c.address, c.near, dialed, c.want)
		}
	}
}

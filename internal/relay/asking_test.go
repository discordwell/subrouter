package relay

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/discordwell/subrouter/session"
)

// "Only here", in this file and in question_test.go: no other test of this package turns red without that rule.

// Another box says where the chat lives that has just lost its home. It goes
// there, also when that box is away for a moment, and it is not sent back to the
// one that is gone.
func TestALostChatGoesWhereAnotherBoxKnowsIt(t *testing.T) {
	for _, away := range []bool{false, true} {
		inWorld(t, "a b c", func(w *world) {
			w.livesOn("s", "a")
			w.box("a").away(errSilent)
			w.likes.Store("s", "")
			before := w.box("b").turns()
			tells := func(rw http.ResponseWriter, r *http.Request) {
				if slices.Contains(reaches(r), w.box("a").Pin) {
					t.Error("a box may send the chat to one that is gone")
				}
				sendTo(w.box("c").Pin, "session_on_another_box")(rw, r)
			}
			w.box("b").says(tells)
			time.Sleep(61 * minute)
			low, high := time.Duration(0), time.Duration(0)
			if away {
				w.box("c").away(syscall.ECONNREFUSED)
				time.Sleep(quietAfter)
				time.AfterFunc(3*minute, w.box("c").back)
				low, high = 3*minute, 3*minute+6*second
			}
			got := w.ask("s")
			if got.text == "c" && got.took == 0 && !away && w.box("b").turns() == before {
				return // it asked c first, by the number of its session
			}
			w.wants(fmt.Sprintf("c is away %v", away), got, "c", low, high)
			if w.home("s") != "c" || w.box("b").turns() != before+1 {
				t.Errorf("it lives on %q, and b was asked %d times", w.home("s"), w.box("b").turns()-before)
			}
		})
	}
}

// A box gives a new chat a place on another one that it reaches and this machine
// does not. Asked again, it knows the chat by that place. Nobody has answered the
// chat there, so nothing is waited for: seen on 2026-12-27 on a Boat machine cut off
// from one router, where a new chat waited until its client gave up.
// Only here: a box to which the chat could not get is not offered again (turn.others).
func TestAPlaceThatAChatCannotGetToIsNotItsHome(t *testing.T) {
	inWorld(t, "a b", func(w *world) {
		w.box("b").away(errSilent)
		placed := false
		w.box("a").says(func(rw http.ResponseWriter, r *http.Request) {
			switch {
			case !slices.Contains(reaches(r), w.box("b").Pin):
				fmt.Fprint(rw, "a")
			case placed:
				sendTo(w.box("b").Pin, "session_on_another_box")(rw, r)
			default:
				placed = true
				sendTo(w.box("b").Pin, ReasonPlaced)(rw, r)
			}
		})
		time.Sleep(11 * second) // the open connections are not trusted any more
		w.wants("b is out of reach", w.ask("s"), "a", 0, 15*second)
		if !placed || w.home("s") != "a" {
			t.Errorf("a gave it a place on b: %v, and it lives on %q", placed, w.home("s"))
		}
	})
}

// Boxes that do not agree send a turn on three times and no more. The last one
// has to decide, and one that sends it on all the same ends it.
func TestBoxesThatDoNotAgreeAreAskedThreeTimes(t *testing.T) {
	for _, obeys := range []bool{true, false} {
		inWorld(t, "a b", func(w *world) {
			asked := 0
			for i, name := range []string{"a", "b"} {
				w.box(name).says(func(rw http.ResponseWriter, r *http.Request) {
					asked++
					other := w.boxes[1-i].Pin
					if obeys && !slices.Contains(reaches(r), other) || asked > 3*movesPerTurn {
						fmt.Fprint(rw, "well then")
						return
					}
					sendTo(other, ReasonPlaced)(rw, r)
				})
			}
			got := w.ask("s")
			if want := map[bool]string{true: "200 well then", false: "502 do not agree"}[obeys]; asked != movesPerTurn+1 || !strings.Contains(fmt.Sprint(got.code, " ", got.text), want[4:]) || fmt.Sprint(got.code) != want[:3] {
				t.Errorf("obeys %v: %v after %d questions", obeys, got, asked)
			}
		})
	}
}

// A box that does not know this machine's token. Its 401 never reaches a client:
// Claude Code would change to the user's own login (PATCHES §79).
// Only here: what a client reads where one box refuses the token and another one the turn (Front.shutOut).
func TestABoxThatDoesNotKnowThisMachine(t *testing.T) {
	inWorld(t, "here a b", func(w *world) {
		w.livesOn("s", "a")
		w.box("a").says(unauthorized)
		w.likes.Store("new", "a")
		w.wants("a new chat goes on at once", w.ask("new"), "here", 0, 0)
		w.wants("a warm one after a minute", w.ask("s"), "here", minute, 2*minute)
		w.livesOn("later", "here")
		w.likes.Store("later", "a")
		w.box("here").says(refuses(ReasonExhausted))
		w.box("b").says(refuses(ReasonExhausted))
		if got := w.ask("later"); got.code != 503 || got.took > 0 {
			t.Error("nobody waits for a box that has refused for so long:", got)
		}
		w.box("here").says(nil)
		if w.home("s") != "here" {
			t.Error("and it does not stay where it went")
		}
		w.box("here").says(unauthorized) // the daemon here answers for a provider, and says so itself
		if got := w.ask("other"); got.code != 401 {
			t.Error("what the daemon here says is the client's to read:", got)
		}
	})
	inWorld(t, "a b", func(w *world) {
		w.box("a").says(unauthorized)
		w.box("b").says(unauthorized)
		w.f.NewToken = "This helps."
		if got := w.ask("s"); got.code != 503 || strings.Contains(got.text, "unauthorized") || !strings.Contains(got.text, `box \"a\" and \"b\" did`) && !strings.Contains(got.text, `box \"b\" and \"a\" did`) ||
			!strings.Contains(got.text, "This helps.") || got.took < minute || got.took > 2*minute {
			t.Error("nobody knows it:", got)
		}
		w.box("a").says(refuses(ReasonExhausted))
		if got := w.ask("s"); got.code != 503 || !strings.Contains(got.text, `box \"b\" did not take`) || !strings.Contains(got.text, "refused: "+ReasonExhausted) || got.took > 0 {
			t.Error("one refuses it, and one has no room:", got)
		}
		w.box("b").says(nil)
		w.wants("b knows it again", w.ask("s"), "b", 0, 0)
		w.box("b").says(func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set(poolHeader, "local")
			http.Error(rw, "the provider's own", 401)
		})
		if got := w.ask("s"); got.code != 401 {
			t.Error("a 401 that the box passes on is the provider's:", got)
		}
	})
}

// A client names an account. Its turn is served where that is, and nowhere else.
// Only here: once that account is spent the turn ends, where any other goes on to the next box (turn.judge).
func TestAPinIsServedWhereItsAccountIs(t *testing.T) {
	inWorld(t, "here a b", func(w *world) {
		pin := []string{"X-Subrouter-Account-ID", "x"}
		w.box("here").says(refuses(ReasonNotHeld))
		w.box("a").says(refuses(ReasonNotHeld))
		for range 2 {
			w.wants("a pinned turn", w.ask("s", pin...), "b", 0, 0)
		}
		asked := w.box("a").turns()
		if asked > 1 || w.home("s") != "" {
			t.Errorf("a was asked %d times, and the chat itself lives on %q", asked, w.home("s"))
		}
		b := w.box("b")
		b.says(refuses(ReasonExhausted))
		if got := w.ask("s", pin...); got.code != 503 || got.text != "refused: "+ReasonExhausted || w.box("a").turns() != asked {
			t.Error("its account is spent, and no other may serve it:", got)
		}
		b.says(refuses(ReasonNotHeld))
		if got := w.ask("other", pin...); got.code != 503 || got.text != "refused: "+ReasonNotHeld || got.took > 0 {
			t.Error("nobody has it:", got)
		}
		b.says(nil)
		b.away(syscall.ECONNREFUSED)
		time.AfterFunc(2*minute, b.back)
		w.wants("the box that may have it cannot be asked", w.ask("third", pin...), "b", 2*minute, 2*minute+6*second)
		w.wants("known there", w.ask("s", pin...), "b", 0, 0)
		b.away(syscall.ECONNREFUSED)
		time.AfterFunc(35*minute, b.back)
		at, others := time.Now(), w.box("here").turns()
		for w.ask("s", pin...).code != 200 {
		}
		if time.Since(at) < 35*minute || w.box("here").turns() != others {
			t.Error("a pinned chat left the box of its account after", time.Since(at))
		}
	})
}

// A long body crosses packed. The box is told how long it was, and unpacks what
// the client had sent.
// Only here: the line of the log about a turn at a box, which status lines and the deploy scripts read, with how much crossed.
func TestALongBodyCrossesPacked(t *testing.T) {
	inWorld(t, "here a", func(w *world) {
		w.likes.Store("s", "a")
		body := `{"model":"m","messages":"` + strings.Repeat("the same again. ", 8<<10) + `"}`
		var got, stated string
		var crossed int64
		w.box("a").says(func(_ http.ResponseWriter, r *http.Request) {
			line, _ := io.ReadAll(r.Body)
			stated, crossed = r.Header.Get(PackedHeader), int64(len(line))
			unpack, _ := zstd.NewReader(bytes.NewReader(line), zstd.WithDecoderConcurrency(1))
			defer unpack.Close()
			text, _ := io.ReadAll(unpack)
			got = string(text)
		})
		for range 2 { // asked for, and sent at once
			got = ""
			r := w.request(w.Context(), "s")
			r.Body, r.ContentLength = io.NopCloser(strings.NewReader(body)), int64(len(body))
			response, err := w.client.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			if got != body || stated != fmt.Sprint("zstd ", len(body)) || crossed > int64(len(body)/10) {
				t.Errorf("of %d bytes %d crossed, stated as %q, and the box unpacked %d", len(body), crossed, stated, len(got))
			}
			if line := fmt.Sprintf("bytes=%d sent=%d\n", len(body), crossed); !strings.Contains(w.logged(), line) {
				t.Error("the log does not say", line)
			}
		}
		w.box("a").says(func(_ http.ResponseWriter, r *http.Request) {
			stated, crossed = r.Header.Get(PackedHeader), r.ContentLength
		})
		r := w.request(w.Context(), "s", "Content-Encoding", "gzip")
		r.Body, r.ContentLength = io.NopCloser(strings.NewReader(body)), int64(len(body))
		if response, err := w.client.Do(r); err != nil || stated != "" || crossed != int64(len(body)) {
			t.Errorf("a body that its client has packed: %v %v, %d of %d bytes crossed, stated as %q", response, err, crossed, len(body), stated)
		}
	})
}

// The daemon here and the front both know where a chat was last answered, and the
// later one is right. An older note of the daemon calls no chat back from its box.
func TestTheLaterUseSaysWhereAChatLives(t *testing.T) {
	inWorld(t, "here a", func(w *world) {
		w.livesOn("s", "a")
		time.Sleep(10 * minute)
		var used atomic.Pointer[time.Time]
		w.box("here").Used = func(_, session string) time.Time { return *used.Load() }
		for ago, want := range map[time.Duration]string{20 * minute: "a", 5 * minute: "here"} {
			at, asked := time.Now().Add(-ago), w.box("here").turns()
			used.Store(&at)
			w.likes.Store("s", want)
			w.wants(fmt.Sprint("the daemon here used it ", ago, " ago, and a 10 minutes ago"), w.ask("s", "X-Claude-Code-Agent-Id", "f", "X-Claude-Code-Agent-Type", "fork"), want, 0, 0)
			if n := w.box("here").turns() - asked; want == "a" && n != 0 {
				t.Error("the daemon here was asked about a chat that lives on a")
			}
		}
	})
}

// On a machine without a daemon a subagent begins at the box that has its chat, which knows
// what they share.
// Only here: which box is asked first for a chat without a place, where no daemon is that sees all accounts (Front.findHome).
func TestASubagentBeginsAtTheBoxOfItsChat(t *testing.T) {
	for _, home := range []string{"a", "b"} {
		inWorld(t, "a b", func(w *world) {
			w.livesOn("s", home)
			w.likes.Store("s", "")
			w.wants("its first turn", w.ask("s", "X-Claude-Code-Agent-Id", "7", "X-Claude-Code-Agent-Type", "Explore"), home, 0, 0)
		})
	}
}

// A box whose account rests after too many requests, and that names no time to wait, says so to the client of a chat that lives
// there. A request on a small model goes elsewhere for that, and so does a chat that is new to the box: until 2026-12-29 its agent
// got the 503 while another account had room.
// Only here: the model that the head names says that a request is a small one, and what a small one does at such a box.
func TestAPausedAccountKeepsItsChat(t *testing.T) {
	inWorld(t, "here a", func(w *world) {
		w.livesOn("s", "a")
		w.likes.Store("s", "")
		w.box("a").says(refuses(ReasonPaused))
		if got := w.ask("s"); got.code != 503 || got.text != "refused: "+ReasonPaused || got.took > 0 {
			t.Error("the chat itself:", got)
		}
		w.wants("a title on a small model", w.ask("s", "X-Subrouter-Model", "claude-haiku-5"), "here", 0, 0)
	})
	inWorld(t, "a b", func(w *world) {
		w.box("a").says(refuses(ReasonPaused))
		w.box("b").says(refuses(ReasonPaused))
		if got := w.ask("new"); got.code != 503 || got.text != "refused: "+ReasonPaused || got.took > 0 {
			t.Error("a new chat, and every account rests:", got)
		}
		for _, rests := range []string{"a", "b"} {
			w.box("a").says(nil)
			w.box("b").says(nil)
			w.box(rests).says(refuses(ReasonPaused))
			w.wants("a new chat, and "+rests+" rests", w.ask("new, "+rests), map[string]string{"a": "b", "b": "a"}[rests], 0, 0)
		}
	})
}

// What a box is told, and what it is not told: the client's own credentials stay
// on its machine.
// Only here: the box hears whether a daemon stands behind the front (FrontHeader). If it does, the box hands it a chat that
// has to leave its account, and else places the chat itself (proxy.handsBack).
func TestWhatABoxIsTold(t *testing.T) {
	for boxes, front := range map[string]string{"here a": FrontDecides, "a": "1"} {
		inWorld(t, boxes, func(w *world) {
			w.livesOn("s", "a")
			w.ask("s", "Authorization", "Bearer mine", "X-Api-Key", "mine", "Idempotency-Key", "7")
			a := w.box("a")
			first, last := a.seen[0].head, a.latest()
			for name, want := range map[string]string{"Authorization": "Bearer tok", "X-Api-Key": "", FrontHeader: front, "Idempotency-Key": "7", "Expect": ""} {
				if got := last.Get(name); got != want {
					t.Errorf("%s: it reads %s %q, want %q", boxes, name, got, want)
				}
			}
			// Without that name a box takes the turn for a client's own.
			if to := last[http.CanonicalHeaderKey(ReachesHeader)]; len(to) != 1 || strings.Contains(boxes, "here") != (to[0] == w.boxes[0].Pin && to[0] != a.Pin) {
				t.Errorf("%s: it may send the turn on to %q", boxes, to)
			}
			if boxes == "a" && first.Get("Expect") == "" {
				t.Error("the body of a new chat goes out before the box has decided")
			}
		})
	}
}

// A turn that names no session has an ID that is made up. It goes to a box under the one
// by which the daemon here has kept a place there for it, or the box ranks it anew.
// Only here: such a turn gets no place, or all of them would share one (places.set).
func TestAnUnnamedTurnKeepsItsMadeUpID(t *testing.T) {
	inWorld(t, "here a", func(w *world) {
		for _, headers := range [][]string{nil, {"Idempotency-Key", "k1"}} {
			a, here := w.box("a"), ""
			w.box("here").says(func(rw http.ResponseWriter, r *http.Request) {
				here = session.ExtractID(r, 1<<20)
				sendTo(a.Pin, ReasonPlaced)(rw, r)
			})
			w.wants("a script's turn", w.ask("", headers...), "a", 0, 0)
			if there := a.latest().Get("X-Subrouter-Session"); there != here || session.Unnamed(here) != (headers == nil) {
				t.Errorf("%v: a knows it as %q, and the daemon here as %q", headers, there, here)
			}
		}
	})
}

// A box that is asked for a chat may know it on another one. The front tells it
// when that is over, or it would wait for a box that is gone.
// Only here: when a front sends LeftHeader, and when it does not. The tests of proxy that read it write it by hand.
func TestABoxIsToldThatAChatHasLeft(t *testing.T) {
	for name, leaves := range map[string]func(a *fakeBox){
		"its box has no room": func(a *fakeBox) { a.says(refuses(ReasonExhausted)) },
		"its box is silent":   func(a *fakeBox) { a.away(errSilent); time.Sleep(61 * minute) },
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, "a b", func(w *world) {
				w.livesOn("s", "a")
				b := w.box("b")
				if b.turns() > 0 && b.seen[0].head.Get(LeftHeader) != "" {
					t.Error("b is told that a new chat has left")
				}
				w.likes.Store("s", "")
				leaves(w.box("a"))
				w.wants("the chat", w.ask("s"), "b", 0, 0)
				if got, want := b.latest().Get(LeftHeader), map[bool]string{true: LeftSilent, false: ReasonExhausted}[strings.Contains(name, "silent")]; got != want {
					t.Errorf("b is told that the chat has left because of %q, want %q", got, want)
				}
				w.wants("then it lives on b", w.ask("s"), "b", 0, 0)
				if got := b.latest().Get(LeftHeader); got != "" {
					t.Error("b is told that the chat has left it")
				}
			})
		})
	}
	// One that the daemon here has just given the chat to is told nothing: it would take
	// that for an order to pick another account.
	inWorld(t, "here a b", func(w *world) {
		w.livesOn("s", "a")
		w.likes.Store("s", "")
		w.box("a").away(errSilent)
		time.Sleep(61 * minute)
		w.wants("the chat", w.ask("s"), "b", 0, 0)
		if b := w.box("b"); b.latest().Get(LeftHeader) != "" {
			t.Error("b is told that the chat has left, and it was just given to b")
		}
	})
}

// Token counts, analytics, titles and forks follow their chat and take it nowhere
// (PATCHES §21, §115, §141).
// Only here: a subagent has a place of its own, and a small request takes no chat from the box where its cache is.
func TestOnlyATurnSetsAPlace(t *testing.T) {
	inWorld(t, "here a b", func(w *world) {
		w.livesOn("s", "a")
		w.box("here").says(refuses(ReasonExhausted))
		side := map[string][]string{
			"a token count":            {"path", "/v1/messages/count_tokens"},
			"analytics":                {"path", "/backend-api/codex/analytics-events"},
			"a fork":                   {"X-Claude-Code-Agent-Id", "f1", "X-Claude-Code-Agent-Type", "fork"},
			"a title on a small model": {"X-Subrouter-Model", "claude-haiku-5"},
		}
		for name, headers := range side {
			w.wants(name, w.ask("s", headers...), "a", 0, 0)
		}
		w.box("a").says(refuses(ReasonExhausted))
		for name, headers := range side {
			if w.wants(name, w.ask("s", headers...), "b", 0, 0); w.home("s") != "a" {
				t.Errorf("%s took its chat to %s", name, w.home("s"))
			}
		}
		w.wants("a subagent", w.ask("s", "X-Claude-Code-Agent-Id", "7", "X-Claude-Code-Agent-Type", "general-purpose"), "b", 0, 0)
		if w.home("s:agent-7") != "b" || w.home("s") != "a" {
			t.Errorf("the subagent lives on %q and its session on %q, want b and a", w.home("s:agent-7"), w.home("s"))
		}
		w.box("b").says(func(rw http.ResponseWriter, _ *http.Request) { http.Error(rw, "bad request", 400) })
		if got := w.ask("s"); got.code != 400 || w.home("s") != "a" {
			t.Error("a turn that failed moved its chat:", got)
		}
		// A chat that is all on the small model is free to move.
		small := side["a title on a small model"]
		for _, box := range []string{"b", "a"} {
			w.box("a").says(refuses(ReasonExhausted))
			w.box("b").says(w.box("a").reply)
			w.box(box).says(nil)
			if w.ask("small", small...); w.home("small") != box {
				t.Errorf("a chat on Haiku lives on %q, want %s", w.home("small"), box)
			}
		}
	})
}

// An answer that breaks in its middle must look broken to the client, whoever
// gave it. A refusal that breaks costs nothing: the turn goes on.
func TestABrokenAnswerLooksBroken(t *testing.T) {
	inWorld(t, "here a", func(w *world) {
		breaks := func(status int, reason string) http.HandlerFunc {
			return func(rw http.ResponseWriter, _ *http.Request) {
				rw.Header().Set(ReasonHeader, reason)
				rw.WriteHeader(status)
				fmt.Fprint(rw, "half of ")
				_ = http.NewResponseController(rw).Flush()
				panic(http.ErrAbortHandler)
			}
		}
		for _, box := range []string{"here", "a"} {
			w.likes.Store(box, box)
			w.box(box).says(breaks(200, ""))
			if box == "a" {
				w.box("here").says(nil)
			}
			response, err := w.client.Do(w.request(w.Context(), box))
			if err != nil {
				t.Fatal(err)
			}
			if text, err := io.ReadAll(response.Body); err == nil || string(text) != "half of " {
				t.Errorf("by %s: the client read %q and %v", box, text, err)
			}
			response.Body.Close()
		}
		w.box("a").says(nil)
		w.box("here").says(breaks(503, ReasonExhausted))
		w.wants("the daemon here refuses and breaks off", w.ask("s"), "a", 0, 0)
	})
}

// Two boxes hold what the front knows of a chat: an answer that ends late does
// not call back one that has moved meanwhile.
func TestALateEndCallsNoChatBack(t *testing.T) {
	inWorld(t, "here a b", func(w *world) {
		w.livesOn("s", "a")
		w.box("a").says(func(rw http.ResponseWriter, r *http.Request) {
			_ = http.NewResponseController(rw).Flush()
			time.Sleep(10 * minute)
		})
		long := w.sends("s")
		w.box("a").says(refuses(ReasonExhausted))
		w.box("here").says(refuses(ReasonExhausted))
		w.wants("the next turn", w.ask("s"), "b", 0, 0)
		if <-long; w.home("s") != "b" {
			t.Error("it lives on", w.home("s"))
		}
	})
}

// A socket goes where its chat is, and the chat stays warm for as long as it is
// used.
// Only here: the use of a socket whose bytes a relay passes on as they are (openSocket).
func TestASocketGoesWhereItsChatIs(t *testing.T) {
	inWorld(t, "here b", func(w *world) {
		w.likes.Store("s", "b")
		w.box("b").says(func(rw http.ResponseWriter, r *http.Request) {
			conn, buf, _ := http.NewResponseController(rw).Hijack()
			defer conn.Close()
			fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			for {
				line, err := buf.ReadString('\n')
				if err != nil {
					return
				}
				fmt.Fprintf(conn, "b got %s", line)
			}
		})
		response, conn, reader := w.upgrade("s")
		if response.StatusCode != 101 {
			t.Fatal(response.Status)
		}
		for range 5 {
			fmt.Fprintf(conn, "ping\n")
			if line, _ := reader.ReadString('\n'); line != "b got ping\n" {
				t.Fatal(line)
			}
			time.Sleep(50 * minute)
			if w.home("s") != "b" {
				t.Fatal("the chat went cold while its socket was in use")
			}
		}
		conn.Close()
	})
}

// The owner, 2026-11-19: "if I have Tailscale on, it should prefer Tailscale".
// Only here: both ways to a box and which one is tried first (Box.dial). While the tunnel is silent the public way begins
// beside it after two seconds, and comes first for a minute.
func TestATurnGoesOverTheTailnetWhileThisMachineIsOnIt(t *testing.T) {
	inWorld(t, "here a", func(w *world) {
		a := w.box("a")
		var on atomic.Bool
		var mu sync.Mutex
		var ways []string
		type path func(ctx context.Context, network, address string) (net.Conn, error)
		dial := path(a.dialTCP)
		paths := map[string]path{"tailnet": dial, "public": dial}
		is := func(way string, now path) { mu.Lock(); defer mu.Unlock(); paths[way] = now }
		silent := func(ctx context.Context, _, _ string) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() }
		takes := func(context.Context, string, string) (net.Conn, error) { // in eleven days of December 2026 a handshake hung so 343 times
			line, _ := newMemConn()
			line.lose(nil)
			return line, nil
		}
		slow := func(ctx context.Context, network, address string) (net.Conn, error) {
			line, err := dial(ctx, network, address)
			arrives := line.(*memConn).w
			arrives.change(func() { arrives.stalled = true })
			time.AfterFunc(4*second, func() { arrives.change(func() { arrives.stalled = false }) })
			return line, err
		}
		refused := func(context.Context, string, string) (net.Conn, error) { return nil, syscall.ECONNREFUSED }
		a.near, a.onTailnet = "100.64.0.9:443", on.Load
		a.dialTCP = func(ctx context.Context, network, address string) (net.Conn, error) {
			way := map[bool]string{true: "tailnet", false: "public"}[address == a.near]
			mu.Lock()
			ways = append(ways, way)
			dial := paths[way]
			mu.Unlock()
			return dial(ctx, network, address)
		}
		w.likes.Store("s", "a")
		goes := func(when string, took time.Duration, want ...string) {
			t.Helper()
			time.Sleep(rewarmAfter + second) // until those that are kept open are there
			a.transport.CloseIdleConnections()
			mu.Lock()
			ways = nil
			mu.Unlock()
			w.wants(when, w.ask("s"), "a", took, took)
			mu.Lock()
			defer mu.Unlock()
			if ways = slices.Compact(ways); !slices.Equal(ways, want) {
				t.Errorf("%s: it dialed %v, want %v", when, ways, want)
			}
		}
		goes("not on the tailnet", 0, "public")
		on.Store(true)
		goes("on it", 0, "tailnet")
		for when, tunnel := range map[string]path{"its tunnel is silent": silent, "its tunnel takes a connection and is silent": takes} {
			is("tailnet", tunnel)
			goes(when, nearTimeout, "tailnet", "public")
			goes("and a moment later", 0, "public")
			time.Sleep(nearAgain)
			is("tailnet", dial)
			goes("the tunnel is back", 0, "tailnet")
		}
		is("tailnet", slow)
		is("public", refused)
		goes("its tunnel is slow, and there is no other way", 4*second, "tailnet", "public")
		is("public", dial)
		is("tailnet", dial)
		time.Sleep(nearAgain + quietAfter)
		is("tailnet", takes)
		a.transport.CloseIdleConnections()
		w.likes.Store("new", "a")
		w.wants("a new chat, for which the box is looked for first", w.ask("new"), "a", nearTimeout, nearTimeout+second)
		time.Sleep(nearAgain)
		is("tailnet", dial)
		goes("the tunnel is back once more", 0, "tailnet")
		// The tunnel still looks open when this machine has left the tailnet.
		w.wants("one more", w.ask("s"), "a", 0, 0)
		mu.Lock()
		ways = nil
		mu.Unlock()
		on.Store(false)
		w.wants("this machine left it with a connection open", w.ask("s"), "a", 0, 0)
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(slices.Compact(ways), []string{"public"}) {
			t.Error("then it dialed", ways)
		}
	})
}

// goesTo is a connection that says where it went, and keeps what this machine sent on it.
type goesTo struct {
	net.Conn
	at   string
	sent *syncText
}

type syncText struct {
	mu   sync.Mutex
	text strings.Builder
}

func (s *syncText) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.text.Write(p)
}

// taken is what came since the last time.
func (s *syncText) taken() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.text.Reset()
	return s.text.String()
}

func (c goesTo) RemoteAddr() net.Addr { return net.TCPAddrFromAddrPort(netip.MustParseAddrPort(c.at)) }

func (c goesTo) Write(p []byte) (int, error) {
	_, _ = c.sent.Write(p)
	return c.Conn.Write(p)
}

// A box that is known by plain http gets its token and its chats through Tailscale, which
// encrypts them, or not at all (found 2026-12-28).
// Only here: any use of a box without a pin at all (NewBox, Box.inTheClear).
func TestNothingGoesInTheClear(t *testing.T) {
	for at, want := range map[string]struct{ off, on bool }{
		"127.0.0.1:31415":            {true, true},
		"100.64.0.9:31415":           {false, true},
		"[fd7a:115c:a1e0::9]:31415":  {false, true},
		"192.168.1.5:31415":          {false, false},
		"[::ffff:203.0.113.5]:31415": {false, false},
	} {
		t.Run(at, func(t *testing.T) {
			inWorld(t, "here a", func(w *world) {
				a, sent := w.box("a"), &syncText{}
				var on atomic.Bool
				box, err := NewBox(At{Name: "a", Address: "http://" + at, Token: "tok", OnTailnet: on.Load}, pinnedTo)
				if err != nil {
					t.Fatal(err)
				}
				listener := newMemListener()
				server := &http.Server{Handler: http.HandlerFunc(a.serve)}
				go server.Serve(listener)
				defer server.Close()
				box.dialTCP = func(ctx context.Context, _, _ string) (net.Conn, error) {
					conn, err := listener.dial(ctx)
					return goesTo{conn, at, sent}, err
				}
				a.Box = box
				w.moved.Store(&[]*Box{w.box("here").Box, box})
				w.likes.Store("s", "a")
				turn := func(when string, want bool) {
					t.Helper()
					got := w.ask("s")
					if went := sent.taken(); (got.text == "a") != want || strings.Contains(went, "tok") != want || !want && went != "" {
						t.Errorf("%s: %v, and %q was sent to %s", when, got, went, at)
					}
				}
				turn("off the tailnet", want.off)
				on.Store(true)
				time.Sleep(minute) // the front looks for a box that it could not reach
				sent.taken()
				turn("on it", want.on)
				on.Store(false) // and its connections are open
				turn("off it again", want.off)
			})
		})
	}
}

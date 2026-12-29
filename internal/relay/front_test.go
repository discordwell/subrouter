package relay

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	second = time.Second
	minute = time.Minute
)

func TestTheDaemonHereSendsATurnToItsBox(t *testing.T) {
	inWorld(t, "here b", func(w *world) {
		w.likes.Store("s", "b")
		for range 3 {
			w.wants("a turn", w.ask("s"), "b", 0, 0)
		}
		if here, b := w.box("here"), w.box("b"); here.turns() != 1 || b.turns() != 3 {
			t.Errorf("asked here %d times, and b %d times", here.turns(), b.turns())
		}
	})
}

// Every way in which a box can be away for 40 seconds. Its chat waits and goes
// on there, whether the front knew of it or this turn is the first to find out.
func TestAWarmChatWaitsForItsBox(t *testing.T) {
	for name, way := range map[string]error{
		"it refuses":                    syscall.ECONNREFUSED,
		"there is no way":               syscall.EHOSTUNREACH,
		"this machine has no way":       syscall.ENETUNREACH,
		"nothing comes back":            errSilent,
		"its connections break":         errBreaks,
		"it takes and never answers":    errTakes,
		"its handshakes end in a reset": syscall.ECONNRESET,
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, "here a b", func(w *world) {
				w.livesOn("s", "a")
				for _, known := range []bool{false, true} {
					time.Sleep(quietAfter + second)
					w.box("a").away(way)
					time.AfterFunc(40*second, w.box("a").back)
					if known {
						time.Sleep(15 * second)
					}
					w.wants(fmt.Sprintf("known %v", known), w.ask("s"), "a", 20*second, 53*second)
					time.Sleep(minute)
				}
				if here, b := w.box("here"), w.box("b"); here.turns() != 1 || b.turns() != 0 {
					t.Errorf("others were asked too: here %d times, b %d times", here.turns()-1, b.turns())
				}
			})
		})
	}
}

// A web server in front of a daemon that is down answers for it, with the right
// certificate. That is not the box.
func TestWhatAnswersInPlaceOfABoxIsNotTheBox(t *testing.T) {
	inWorld(t, "a", func(w *world) {
		time.Sleep(20 * second)
		w.box("a").broken.Store(true)
		time.AfterFunc(40*second, func() { w.box("a").broken.Store(false) })
		w.wants("a new chat", w.ask("s"), "a", 40*second, 46*second)
	})
}

// What a box says that is there and cannot serve its chat for a moment.
func TestAWarmChatWaitsWhileItsBoxSaysSo(t *testing.T) {
	for name, reply := range map[string]http.HandlerFunc{
		"it reloads":                       refuses(ReasonDraining),
		"it reaches no provider":           again("dns"),
		"it does not know our token a bit": unauthorized,
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, "here a", func(w *world) {
				w.livesOn("s", "a")
				w.box("a").says(reply)
				time.AfterFunc(40*second, func() { w.box("a").says(nil) })
				w.wants(name, w.ask("s"), "a", 40*second, 71*second)
			})
		})
	}
}

// An idle tailnet link drops its first packet (PATCHES §16). Nobody waits for
// that, and nothing is held against the box.
func TestOneLostPacketIsNoSilence(t *testing.T) {
	for _, way := range []error{syscall.ECONNREFUSED, errBreaks} {
		inWorld(t, "here a", func(w *world) {
			a := w.box("a")
			w.livesOn("s", "a")
			a.cut(syscall.ECONNRESET)
			a.meets(way)
			dial := a.dialTCP
			a.dialTCP = func(ctx context.Context, network, address string) (net.Conn, error) {
				defer a.meets(nil) // from the second one on
				return dial(ctx, network, address)
			}
			w.wants("a turn", w.ask("s"), "a", 0, 0)
			if strings.Contains(w.logged(), "silent") {
				t.Error("the box counts as silent")
			}
		})
	}
}

// Turns share a look. A client that gives up meanwhile takes it from nobody.
func TestALookOutlivesWhoeverAskedForIt(t *testing.T) {
	inWorld(t, "a", func(w *world) {
		w.livesOn("s", "a")
		time.Sleep(quietAfter + rewarmAfter + second)
		w.box("a").slowly.Store(int64(second))
		dials := w.box("a").dialed()
		ctx, leave := context.WithTimeout(w.Context(), second/2)
		defer leave()
		go func() {
			if response, err := w.client.Do(w.request(ctx, "new one")); err == nil {
				response.Body.Close()
				t.Error("the first client was to leave before its answer")
			}
		}()
		time.Sleep(second / 4)
		w.wants("the second one", w.ask("new two"), "a", 3*second/4, 3*second/4)
		if strings.Contains(w.logged(), "is silent") || w.box("a").dialed() != dials {
			t.Error("the box counts as silent, or was asked more than once")
		}
	})
}

// After a change of network each open connection is dead, and the box is fine
// (2026-12-22). A chat that lives there finds out by its first turn, and any other
// one looks before it goes.
func TestDeadConnectionsCostNoTurn(t *testing.T) {
	for session, took := range map[string]time.Duration{"s": askAfter, "new": askAnew} {
		inWorld(t, "here a", func(w *world) {
			w.livesOn("s", "a")
			w.likes.Store("new", "a")
			time.Sleep(20 * second)
			w.box("a").cut(nil)
			w.wants("the first turn after it", w.ask(session), "a", took, took)
			w.wants("the next one", w.ask("s"), "a", 0, 0)
		})
	}
}

// A gateway that refuses new connections lets the open ones pass (2026-11-19). A
// turn that finds none open waits for one, and goes nowhere else.
func TestOpenConnectionsServeWhereNewOnesAreRefused(t *testing.T) {
	inWorld(t, "here a b", func(w *world) {
		w.livesOn("s", "a")
		w.livesOn("slow", "a")
		a, slow := w.box("a"), make(chan bool)
		a.says(func(rw http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Subrouter-Session") == "slow" {
				<-slow
			}
			_, _ = io.WriteString(rw, "a")
		})
		time.Sleep(20 * second)
		w.outside(syscall.ECONNREFUSED)
		for _, b := range w.boxes[1:] {
			b.meets(syscall.ECONNREFUSED)
		}
		// More turns than there are open connections: some of them have to dial.
		var all []<-chan answer
		for range 12 {
			all = append(all, w.sends("slow"))
		}
		time.AfterFunc(minute, func() { close(slow) })
		w.wants("a turn with no connection left", w.ask("s"), "a", 50*second, 2*minute)
		for _, got := range all {
			w.wants("a slow one", <-got, "a", 50*second, 3*minute)
		}
		if b := w.box("b"); b.turns() != 0 {
			t.Error("b was asked", b.turns(), "times")
		}
	})
}

// Behind that gateway a box can also be slow to answer over an open connection. A
// look that gave up on it would close it, and no new one can be had.
func TestASlowAnswerCostsNoOpenConnection(t *testing.T) {
	inWorld(t, "a", func(w *world) {
		w.livesOn("s", "a")
		a := w.box("a")
		time.Sleep(20 * second)
		a.meets(syscall.ECONNREFUSED)
		w.outside(syscall.ECONNREFUSED)
		a.slowly.Store(int64(nearTimeout + second))
		for i := range 8 { // more than there are open connections
			w.wants("a new chat", w.ask(fmt.Sprint("new", i)), "a", nearTimeout+second, nearTimeout+second)
			time.Sleep(20 * second)
		}
	})
}

// Where a chat goes whose box, a, is silent, and when. The owner, 2026-12-25: "can we
// run them on another box without busting cache. If we can't, we should wait for an
// hour."
func TestAChatLeavesABoxOnlyWhenItsCacheIsGone(t *testing.T) {
	type story struct {
		name  string
		boxes string
		play  func(w *world)
		want  string
		after time.Duration // since its last answer, when a went away
		body  string
	}
	silent := func(w *world) { w.box("a").away(errSilent) }
	for _, c := range []story{
		{"b is there", "here a b", silent, "b", 60 * minute, ""},
		{"on a machine without accounts", "a b", silent, "b", 60 * minute, ""},
		{"it refuses", "here a b", func(w *world) { w.box("a").away(syscall.ECONNREFUSED) }, "b", 60 * minute, ""},
		{"it takes connections and never answers", "here a b", func(w *world) { w.box("a").away(errTakes) }, "b", 60 * minute, ""},
		{"it is there and reaches no provider", "here a b", func(w *world) { w.box("a").says(again("dns")) }, "b", 60 * minute, ""},
		{"b has no room", "here a b", func(w *world) { silent(w); w.box("b").fills() }, "here", 60 * minute, ""},
		{"b is gone with it", "here a b", func(w *world) { silent(w); w.box("b").away(errSilent) }, "here", 60 * minute, ""},
		{"b falls silent just before", "here a b", func(w *world) { silent(w); time.AfterFunc(55*minute, func() { w.box("b").away(errSilent) }) }, "here", 70 * minute, ""},
		{"b reloads just then", "here a b", func(w *world) {
			silent(w)
			w.box("b").says(refuses(ReasonDraining))
			time.AfterFunc(61*minute, func() { w.box("b").says(nil) })
		}, "b", 61 * minute, ""},
		{"b reaches no provider", "here a b", func(w *world) { silent(w); w.box("b").says(again("dns")) }, "here", 62 * minute, ""},
		{"this machine is offline then", "here a b", func(w *world) {
			silent(w)
			time.AfterFunc(20*minute, func() { w.box("b").away(syscall.ENETUNREACH); w.box("here").says(again("dns")) })
			time.AfterFunc(75*minute, func() { w.box("here").says(nil) })
			time.AfterFunc(75*minute+20*second, func() { w.box("b").back() })
		}, "b", 75 * minute, ""},
		{"a laptop with one box", "here a", silent, "here", 60 * minute, ""},
		{"it asks for the short cache", "here a b", silent, "b", 5 * minute, short},
		{"the short one, and a text speaks of the long one", "here a b", silent, "b", 5 * minute, quoted},
		{"it asks for both", "here a b", silent, "b", 60 * minute, mixed},
		{"it asks for both, the short one first", "here a b", silent, "b", 60 * minute, mixedToo},
	} {
		t.Run(c.name, func(t *testing.T) {
			inWorld(t, c.boxes, func(w *world) {
				w.livesOn("other", "a")
				w.livesOn("s", "a")
				w.likes.Store("s", "") // whom it asks now serves it
				at := time.Now()
				c.play(w)
				// A turn that left on a dead connection may be running on a, and goes nowhere else.
				w.sends("other")
				time.Sleep(90 * second)
				body := cmp.Or(c.body, `{"model":"m"}`)
				w.asksUntil("s", c.want, "body", body)
				// A turn that waits looks up every 30 seconds at the latest, and one look in 30
				// seconds counts against b.
				if took := time.Since(at); took < c.after || took > c.after+2*minute {
					t.Errorf("it moved after %v, want %v", took, c.after)
				}
				w.box("a").back()
				w.box("a").says(nil)
				if b := w.boxes[len(w.boxes)-1]; b.name == "b" {
					b.back()
					b.says(nil)
				}
				time.Sleep(minute)
				w.wants("it stays where it went", w.ask("s", "body", body), c.want, 0, 0)
			})
		})
	}
}

// The hour begins anew with each answer.
func TestAnAnswerStartsTheHourAnew(t *testing.T) {
	inWorld(t, "here a b", func(w *world) {
		w.livesOn("s", "a")
		w.likes.Store("s", "")
		a := w.box("a")
		a.away(errSilent)
		time.Sleep(40 * minute)
		a.back()
		time.Sleep(20 * second)
		w.wants("its box is back", w.ask("s"), "a", 0, 0)
		at := time.Now()
		a.away(errSilent)
		w.asksUntil("s", "b")
		if took := time.Since(at); took < 60*minute {
			t.Error("it left", took, "after its last answer")
		}
	})
}

// asksUntil sends a turn again and again, as its client does, until box answers.
func (w *world) asksUntil(session, box string, headers ...string) {
	w.Helper()
	for range 100 {
		got := w.ask(session, headers...)
		if got.code == 200 {
			if got.text != box {
				w.Errorf("answered by %s, want %s", got.text, box)
			}
			return
		}
		if got.code != 503 && got.code != 502 || got.head.Get("Retry-After") > "60" {
			w.Errorf("its client got %v", got)
		}
		time.Sleep(second)
	}
	w.Error("it was never answered")
}

// For 59 minutes after its last answer nothing moves a chat, whatever keeps its box
// away.
func TestAWarmChatStaysWhateverKeepsItsBoxAway(t *testing.T) {
	for name, c := range map[string]struct {
		boxes string
		play  func(w *world)
	}{
		"this machine is offline": {"here a b", func(w *world) {
			w.outside(syscall.ENETUNREACH)
			w.box("a").away(syscall.ENETUNREACH)
			w.box("b").away(syscall.ENETUNREACH)
		}},
		"a gateway refuses all, and the way to its box opens last": {"here a b", func(w *world) {
			w.outside(syscall.ECONNREFUSED)
			w.box("a").away(syscall.ECONNREFUSED)
			w.box("b").away(syscall.ECONNREFUSED)
			time.AfterFunc(58*minute, func() { w.outside(nil) })
			time.AfterFunc(58*minute+20*second, w.box("b").back)
		}},
		"a gateway refuses new connections and lets those to the other box pass": {"here a b", func(w *world) {
			w.outside(syscall.ECONNREFUSED)
			w.box("a").away(syscall.ECONNREFUSED)
			w.box("b").meets(syscall.ECONNREFUSED)
			w.likes.Store("busy", "b")
			go func() { // with something to say on them, so that they stay open
				for range 88 {
					w.ask("busy")
					time.Sleep(40 * second)
				}
			}()
		}},
		"both boxes are silent, and nothing else tells that this machine is online": {"a b", func(w *world) {
			w.box("a").away(errSilent)
			w.box("b").away(errSilent)
		}},
		"the only box of a machine without accounts": {"a", func(w *world) { w.box("a").away(errSilent) }},
		"the box alone is gone":                      {"here a b", func(w *world) { w.box("a").away(errSilent) }},
		"this machine alone has no way to its box":   {"here a b", func(w *world) { w.box("a").away(syscall.ENETUNREACH) }},
		"its box reaches no provider":                {"here a b", func(w *world) { w.box("a").says(again("dns")) }},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, c.boxes, func(w *world) {
				w.livesOn("s", "a")
				w.likes.Store("s", "")
				at := time.Now()
				c.play(w)
				time.AfterFunc(59*minute, func() { w.box("a").back(); w.box("a").says(nil) })
				w.asksUntil("s", "a")
				if took := time.Since(at); took < 59*minute {
					t.Errorf("answered after %v", took)
				}
			})
		})
	}
}

// A lid that was closed makes a gap between two looks, and what a box still says
// on an open connection is a sign of life.
func TestWhatCountsAgainstABox(t *testing.T) {
	for _, c := range []struct {
		name        string
		since, last time.Duration // before now
		heard       time.Duration
		gone, after bool // before this look and with it
	}{
		{"looked for all the time", 15 * minute, 30 * second, 40 * minute, false, true},
		{"it is gone already", 16 * minute, 30 * second, 40 * minute, true, true},
		{"a lid was closed since the last look", 40 * minute, 20 * minute, 60 * minute, false, false},
		{"it said something on an open connection since", 20 * minute, 30 * second, 10 * second, true, false},
	} {
		now := time.Now().Round(0)
		b := &Box{silence: &silence{err: errors.New("no answer")}, counted: Silence{Began: now.Add(-c.since), Since: now.Add(-c.since), Last: now.Add(-c.last)}}
		b.heard.Store(now.Add(-c.heard).UnixNano())
		gone := func() bool { return b.Silence().State(time.Now()) == Gone }
		if gone() != c.gone {
			t.Errorf("%s: gone before the look: %v", c.name, !c.gone)
		}
		b.count()
		if gone() != c.after {
			t.Errorf("%s: gone with the look: %v", c.name, !c.after)
		}
		if b.counted.Last != b.counted.Last.Round(0) {
			t.Errorf("%s: it carries the clock that stops while a Mac sleeps", c.name)
		}
	}
}

// Behind a gateway that refuses new connections one box can have lost its open ones,
// as in its restart, while another still answers over its own. That is no silence of
// the first: only a new connection tells that this machine is online.
func TestAnOpenConnectionElsewhereProvesNothingAgainstABox(t *testing.T) {
	inWorld(t, "here a b", func(w *world) {
		w.livesOn("s", "a")
		w.livesOn("t", "b")
		time.Sleep(20 * second)
		w.outside(syscall.ECONNREFUSED)
		a, b := w.box("a"), w.box("b")
		b.meets(syscall.ECONNREFUSED)
		a.away(syscall.ECONNREFUSED)
		var waits []<-chan answer
		for range 20 {
			waits = append(waits, w.sends("s"))
			w.wants("a turn on the other box", w.ask("t"), "b", 0, second)
			time.Sleep(minute)
		}
		if got := a.Silence().State(time.Now()); got == Down || got == Gone {
			t.Errorf("a counts as %v, and this machine can reach nothing new: %+v", got, a.Silence())
		}
		if n := strings.Count(w.logged(), `"a box is silent, trying again" box=b`); n > 0 {
			t.Errorf("b was silent %d times, and answered all the time over the connections that it had", n)
		}
		a.back()
		b.back()
		for _, got := range waits {
			<-got
		}
	})
}

// A silent box is looked for by one, however many wait for it, and every few
// seconds. This machine's own way out is tried less often.
func TestASilentBoxIsNotStormed(t *testing.T) {
	inWorld(t, "here a", func(w *world) {
		a := w.box("a")
		for i := range 200 {
			w.livesOn("s"+strconv.Itoa(i), "a")
		}
		a.away(syscall.ECONNREFUSED)
		time.Sleep(20 * second)
		before, proofs := a.dialed(), w.looks()
		var all []<-chan answer
		for i := range 200 {
			all = append(all, w.sends("s"+strconv.Itoa(i)))
		}
		time.Sleep(5 * minute)
		if dials := a.dialed() - before; dials > 130 || dials < 110 {
			t.Errorf("%d new connections in five minutes, want two every 5 seconds", dials)
		}
		if n := w.looks() - proofs; n > 11 || n < 9 {
			t.Errorf("%d looks elsewhere in five minutes, want one every 30 seconds", n)
		}
		first := a.turns()
		a.back()
		for _, got := range all {
			if answer := <-got; answer.code != 200 || answer.took > 5*minute+6*second {
				t.Fatal("it waited on after its box was back:", answer)
			}
		}
		at := map[time.Duration]int{}
		for _, turn := range a.seen[first:] {
			at[turn.at]++
		}
		if len(at) < 100 {
			t.Errorf("200 turns came to the box at %d moments", len(at))
		}
	})
}

// Nobody asks a box, and all the same the front knows that it is silent.
func TestABoxThatNobodyAsksIsFoundSilent(t *testing.T) {
	inWorld(t, "a b", func(w *world) {
		w.livesOn("s", "a")
		w.likes.Store("s", "")
		w.box("a").away(errSilent)
		time.Sleep(61 * minute)
		w.wants("the first turn after it", w.ask("s"), "b", 0, 0)
	})
}

// A chat that was idle for more than an hour has no cache to wait for. While its box
// answers it is a new one, and this machine's daemon says where it goes. Of a box that
// is silent nobody tells that daemon, and it comes after the other boxes.
func TestAnIdleChatWaitsForNobody(t *testing.T) {
	for boxes, want := range map[string]string{"here a": "here", "here a b": "b"} {
		inWorld(t, boxes, func(w *world) {
			w.livesOn("s", "a")
			w.livesOn("other", "a")
			w.likes.Store("s", "")
			w.likes.Store("other", "")
			time.Sleep(61 * minute)
			w.wants("its old box is there", w.ask("other"), "here", 0, 0)
			w.box("a").away(syscall.ECONNREFUSED)
			time.Sleep(4*minute + second) // until the front has found out by itself
			asked := w.box("here").turns()
			w.wants("its old box is away", w.ask("s"), want, 0, 0)
			if n := w.box("here").turns() - asked; want == "here" && n != 1 {
				t.Error("the daemon here was asked", n, "times, so it was told of a box that is silent")
			}
		})
	}
}

// A chat without a box sends two turns, as Claude Code does with a subagent's or a
// title's beside the first. Both go to one box: on two, each would read the whole
// chat anew. The second comes with the first, or while that still runs, and even
// so when the place of the chat is only now being given up.
func TestTwoTurnsOfAChatThatIsPlacedStayTogether(t *testing.T) {
	for name, before := range map[string]func(w *world){
		"a new chat": func(*world) {},
		"a chat whose box is gone": func(w *world) {
			w.livesOn("s", "a")
			w.box("a").away(errSilent)
			time.Sleep(61 * minute)
		},
		"a chat that was idle for an hour": func(w *world) {
			w.livesOn("s", "a")
			time.Sleep(61 * minute)
		},
	} {
		for _, later := range []time.Duration{0, 10 * second} {
			t.Run(fmt.Sprint(name, ", the second after ", later), func(t *testing.T) {
				inOneWorld(t, "a b c", nil, func(w *world) {
					before(w)
					w.likes.Delete("s")
					w.f.Order = nil // the chat's id decides, as in use
					for _, box := range w.boxes {
						box.says(func(rw http.ResponseWriter, r *http.Request) {
							io.Copy(io.Discard, r.Body)
							time.Sleep(30 * second)
							io.WriteString(rw, box.name)
						})
					}
					first := w.sends("s")
					time.Sleep(later)
					second := w.sends("s")
					one, two := <-first, <-second
					if one.code != 200 || two.code != 200 || one.text != two.text || w.home("s") != one.text {
						t.Errorf("one was answered with %v, the other with %v, and the chat lives on %s", one, two, w.home("s"))
					}
				})
			})
		}
	}
}

func TestANewChatGoesOnAtOnce(t *testing.T) {
	for name, play := range map[string]func(w *world){
		"the provider cannot be reached from here": func(w *world) { w.box("here").says(again("dns")) },
		"no account here has room":                 func(w *world) { w.box("here").says(refuses(ReasonExhausted)) },
		"a would be better, and does not know us":  func(w *world) { w.likes.Store("s", "a"); w.box("a").says(unauthorized) },
		"a would be better, and is refused": func(w *world) {
			w.likes.Store("s", "a")
			w.box("a").away(syscall.ECONNREFUSED)
			w.box("here").says(func(rw http.ResponseWriter, r *http.Request) {
				if carried := CarriedFrom(r.Context()); slices.Contains(carried.Reaches, w.box("a").Pin) {
					sendTo(w.box("a").Pin, ReasonPlaced)(rw, r)
				} else if carried.Left == "" {
					t.Error("the daemon is not told that the chat could not get to a")
				} else {
					refuses(ReasonExhausted)(rw, r)
				}
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, "here a b", func(w *world) {
				if play(w); w.box("a").reply == nil {
					w.box("a").says(refuses(ReasonExhausted))
				}
				time.Sleep(11 * second) // the open connections are not trusted any more
				got := w.ask("s")
				if want := map[bool]string{true: "here", false: "b"}[w.box("here").reply == nil]; got.text != want || got.took > second || w.home("s") != want {
					t.Errorf("%v, and it lives on %s, want %s", got, w.home("s"), want)
				}
			})
		})
	}
}

// Everybody who may have room is asked before a turn is refused, however many
// there are, for a new chat and for one whose box has no room any more.
func TestNobodyWithRoomIsLeftOut(t *testing.T) {
	for _, boxes := range []string{"here a b c d", "a b c d"} {
		inWorld(t, boxes, func(w *world) {
			w.livesOn("warm", "a")
			for _, box := range w.boxes {
				box.says(func(rw http.ResponseWriter, r *http.Request) {
					// It knows a better one each time, which has no room either.
					for _, other := range w.boxes {
						if other != box && other.name != "d" && slices.Contains(reaches(r), other.Pin) {
							sendTo(other.Pin, ReasonPlaced)(rw, r)
							return
						}
					}
					refuses(ReasonExhausted)(rw, r)
				})
			}
			w.box("d").says(nil)
			for _, session := range []string{"new", "warm"} {
				if w.wants(session+" among "+boxes, w.ask(session), "d", 0, 0); w.home(session) != "d" {
					t.Error("it lives on", w.home(session))
				}
			}
		})
	}
}

// Every box that is there has refused. A box that is gone holds up no refusal,
// one that is only away does, and one that has just come back takes the turn.
func TestARefusalWaitsForNoBoxThatIsGone(t *testing.T) {
	inWorld(t, "here a b", func(w *world) {
		w.box("here").says(refuses(ReasonExhausted))
		w.box("a").says(refuses(ReasonExhausted))
		b := w.box("b")
		b.away(syscall.ECONNREFUSED)
		waits := w.sends("early")
		time.Sleep(3 * minute)
		b.back()
		w.wants("b was away for a moment", <-waits, "b", 3*minute, 3*minute+6*second)
		b.away(errSilent)
		time.Sleep(20 * minute)
		if got := w.ask("s"); got.code != 503 || !strings.HasPrefix(got.text, "refused") || got.took > 2*lookLast {
			t.Error("b is gone:", got)
		}
		for before := b.dialed(); b.dialed() == before; { // so that a look is under way that will find nothing
			time.Sleep(second / 10)
		}
		b.back()
		w.wants("b has just come back", w.ask("s"), "b", 0, 0)
	})
}

// The words of a box reach the client when nobody takes its turn, and those of
// the daemon here before others', since it sees every account.
func TestTheClientReadsWhatABoxSaid(t *testing.T) {
	inWorld(t, "here a b", func(w *world) {
		w.box("here").says(refuses(ReasonExhausted))
		w.box("a").says(refuses(ReasonLoginRefused))
		w.box("b").says(refuses(ReasonNoAccount))
		if got := w.ask("s"); got.code != 503 || got.text != "refused: "+ReasonExhausted || got.took > 0 {
			t.Error("nobody has room:", got)
		}
		w.box("b").says(nil)
		for _, reason := range []string{ReasonExhausted, ReasonNoAccount, ReasonLoginRefused, ReasonLoginUnusable, ReasonAccountLimit} {
			w.box("here").says(refuses(reason))
			w.box("a").says(refuses(reason))
			w.wants("two say "+reason, w.ask("for "+reason), "b", 0, 0)
		}
		// The same as the provider's own 429, which a box passes on.
		spent := func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set(ReasonHeader, ReasonAccountLimit)
			http.Error(rw, "usage limit reached", http.StatusTooManyRequests)
		}
		w.box("here").says(spent)
		w.box("a").says(spent)
		w.wants("two are at their limit", w.ask("at the limit"), "b", 0, 0)
		w.box("a").says(refuses(ReasonLoginRefused))
		w.box("b").says(refuses(ReasonNoAccount))
		w.box("here").says(again("the Keychain is slow"))
		got := w.ask("s")
		if got.code != 502 || got.text != "not now: the Keychain is slow" || got.took < w.f.Wait || got.took > w.f.Wait+second || got.head.Get(AgainHeader) != "" {
			t.Error("the daemon here could not serve it for eight minutes:", got, got.head)
		}
		// Its last try begins in time and ends after it (2026-12-22).
		w.box("here").says(func(rw http.ResponseWriter, r *http.Request) {
			time.Sleep(50 * second)
			again("the Keychain is slow")(rw, r)
		})
		if got := w.ask("s"); got.text != "not now: the Keychain is slow" {
			t.Error("a slow last try:", got)
		}
	})
	inWorld(t, "a b", func(w *world) {
		w.livesOn("s", "a")
		w.box("a").says(func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("Retry-After", "7000")
			refuses(ReasonAccountLimit)(rw, r)
		})
		w.box("b").says(w.box("a").reply)
		if got := w.ask("s"); got.head.Get("Retry-After") != "60" || got.head.Get(ReasonHeader) != "" {
			t.Error("what only the front should read, or a wait that is too long:", got.head)
		}
		w.box("b").says(nil)
		w.wants("another box has room", w.ask("s"), "b", 0, 0)
		if w.home("s") != "b" {
			t.Error("and the chat lives on", w.home("s"))
		}
	})
	// The provider's own 403 to one request stands over what the others say, and waits for none of them.
	forbids := func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set(ReasonHeader, ReasonRefused)
		http.Error(rw, "not allowed", http.StatusForbidden)
	}
	inWorld(t, "here a b", func(w *world) {
		w.livesOn("s", "a")
		w.box("a").says(forbids)
		w.box("here").says(refuses(ReasonExhausted))
		w.box("b").says(again("its account rests"))
		if got := w.ask("s"); got.code != 403 || got.text != "not allowed" || got.took > 0 || w.home("s") != "a" {
			t.Error("the provider allows no such request:", got, w.home("s"))
		}
		w.box("here").says(again("its account rests"))
		if got := w.ask("new"); got.code != 403 || got.text != "not allowed" || got.took > 0 {
			t.Error("the same for a new chat:", got)
		}
	})
	inWorld(t, "a b", func(w *world) {
		w.livesOn("s", "a")
		w.box("a").says(forbids)
		w.box("b").says(unauthorized)
		if got := w.ask("s"); got.code != 403 || got.text != "not allowed" {
			t.Error("and b does not know this machine's token:", got)
		}
	})
}

// Once anything of a turn has left, its box may be running it, whatever failed
// after that, so only its client sends it again. One such turn was paid for twice
// (2026-12-22).
func TestATurnIsNotRunTwice(t *testing.T) {
	hangUp := func(rw http.ResponseWriter, said string) {
		conn, _, _ := http.NewResponseController(rw).Hijack()
		_, _ = conn.Write([]byte(said))
		_ = conn.Close()
	}
	for name, c := range map[string]struct {
		breaks func(b *fakeBox, rw http.ResponseWriter, r *http.Request)
		after  time.Duration
	}{
		"the line is closed at once":        {func(_ *fakeBox, rw http.ResponseWriter, r *http.Request) { hangUp(rw, "") }, 0},
		"it is reset at once":               {func(b *fakeBox, _ http.ResponseWriter, _ *http.Request) { b.cut(syscall.ECONNRESET) }, 0},
		"it is closed as the answer begins": {func(_ *fakeBox, rw http.ResponseWriter, r *http.Request) { hangUp(rw, "HT") }, 0},
		"it is reset while the box works on it": {func(b *fakeBox, _ http.ResponseWriter, _ *http.Request) {
			time.Sleep(20 * second)
			b.cut(syscall.ECONNRESET)
		}, 20 * second},
		"the box falls silent while it works":    {func(b *fakeBox, _ http.ResponseWriter, r *http.Request) { b.cut(nil); <-r.Context().Done() }, minute},
		"the box asked for the turn's body late": {func(_ *fakeBox, rw http.ResponseWriter, r *http.Request) { hangUp(rw, "") }, 40 * second},
	} {
		for _, chat := range []string{"warm", "new"} {
			for _, headers := range [][]string{nil, {"Idempotency-Key", "1"}} { // net/http takes that for a leave to send it again
				t.Run(fmt.Sprint(name, ", a ", chat, " chat ", headers), func(t *testing.T) {
					inWorld(t, "a", func(w *world) {
						w.livesOn("warm", "a")
						a, before := w.box("a"), w.box("a").turns()
						a.says(func(rw http.ResponseWriter, r *http.Request) {
							if strings.Contains(name, "late") {
								time.Sleep(40 * second)
							}
							_, _ = io.Copy(io.Discard, r.Body)
							c.breaks(a, rw, r)
						})
						if got := w.ask(chat, headers...); got.code != 502 || !strings.Contains(got.text, "the box failed during this turn") || got.took != c.after {
							t.Error(got)
						}
						time.Sleep(minute)
						if n := a.turns() - before; n != 1 {
							t.Errorf("the box got it %d times", n)
						}
					})
				})
			}
		}
	}
}

// A provider may be running a turn for the box that says so. No other box may have it
// until that one has tried it again and says where it goes, or that it has no account.
// That turn went round and round for 8 minutes once its account was spent (2026-12-26).
func TestATurnThatMayRunStaysWithItsBoxUntilThatHasDecided(t *testing.T) {
	inWorld(t, "here a", func(w *world) {
		here, a := w.box("here"), w.box("a")
		for name, decides := range map[string]http.HandlerFunc{"it goes to a": sendTo(a.Pin, ReasonPlaced), "it has no account": refuses(ReasonExhausted)} {
			clears, before := time.Now().Add(30*second), a.turns()
			here.says(func(rw http.ResponseWriter, r *http.Request) {
				if time.Now().After(clears) {
					decides(rw, r)
					return
				}
				if a.turns() != before {
					t.Error(name + ": a had it while a provider may have been running it")
				}
				rw.Header().Set(AgainOnlyHereHeader, "1")
				again("the answer broke off")(rw, r)
			})
			w.wants(name, w.ask(name), "a", 30*second, 62*second)
			for try := 2; try < 5; try++ { // each may be paid for, so the log counts them
				if line := fmt.Sprintf(`"a turn is sent again that a provider may be running" box="(this machine)" session=%q try=%d`, name, try); strings.Count(w.logged(), line) != 1 {
					t.Errorf("%s: the log does not say once: %s", name, line)
				}
			}
		}
	})
}

// While nothing of it has left, a turn is tried again at once: the box closed
// the connection before it had asked for the turn's body, or while it was idle.
func TestATurnThatHasNotLeftIsSentAgain(t *testing.T) {
	inWorld(t, "here a", func(w *world) {
		w.likes.Store("s", "a")
		a, first := w.box("a"), true
		a.says(func(rw http.ResponseWriter, r *http.Request) {
			if first && r.Header.Get("Expect") != "" {
				first = false
				a.cut(syscall.ECONNRESET)
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = io.WriteString(rw, "a")
		})
		w.box("here").says(func(rw http.ResponseWriter, r *http.Request) { again("a will do")(rw, r) })
		w.wants("before the box asked for it", w.ask("s"), "a", 0, 0)
		if first {
			t.Error("the box was not asked first")
		}
		time.Sleep(2 * second)
		a.cut(syscall.ECONNRESET)
		w.wants("the idle connections were closed", w.ask("s"), "a", 0, 0)
	})
}

// What must have its failure at once: Codex goes over to HTTPS when a socket is
// refused, a request can ask not to be tried again, a place among those that wait
// can be missing, and another certificate is no outage.
func TestWhatNeverWaits(t *testing.T) {
	inWorld(t, "here a b", func(w *world) {
		w.livesOn("s", "a")
		a := w.box("a")
		for name, change := range map[string]func(){
			"its box says later": func() { a.says(again("dns")) },
			"its box refuses":    func() { a.says(nil); a.away(syscall.ECONNREFUSED) },
		} {
			change()
			for range 2 {
				at := time.Now()
				if response, conn, _ := w.upgrade("s"); response.StatusCode != 502 || time.Since(at) > 0 {
					t.Errorf("%s, a socket: %d after %v", name, response.StatusCode, time.Since(at))
				} else {
					conn.Close()
				}
				if got := w.ask("s", "X-Subrouter-No-Retry", "1"); got.code < 502 || got.took > 0 {
					t.Errorf("%s, a request that asks for no second try: %v", name, got)
				}
			}
			a.back()
			time.Sleep(10 * second)
		}
		if n := w.box("here").turns() + w.box("b").turns(); n != 1 {
			t.Error("and other boxes were asked for a warm chat")
		}
		a.says(unauthorized)
		w.likes.Store("new", "a")
		w.wants("a request with no second try that no box took yet", w.ask("new", "X-Subrouter-No-Retry", "true"), "here", 0, 0)
		a.says(nil)
		for _, reply := range []http.HandlerFunc{again("dns"), refuses(ReasonExhausted)} {
			w.box("here").says(reply)
			if got := w.ask("another", "X-Subrouter-No-Retry", "yes"); got.code < 502 || got.text == "" || got.took > 0 {
				t.Error("the first box that takes such a request has the last word on it:", got)
			}
		}
	})
	inWorld(t, "here a b", func(w *world) {
		w.livesOn("s", "a")
		a := w.box("a")
		a.cert, _ = certificate()
		a.cut(syscall.ECONNRESET)
		for range 2 {
			if got := w.ask("s"); got.code != 502 || !strings.Contains(got.text, "certificate") || got.took > 0 {
				t.Error("another certificate at its box's address:", got)
			}
		}
		w.likes.Store("new", "a")
		w.wants("a new chat", w.ask("new"), "here", 0, 0)
		time.Sleep(20 * minute)
		if got := w.ask("s"); got.code != 502 {
			t.Error("and it is never gone:", got)
		}
		w.likes.Store("s", "")
		time.Sleep(41 * minute)
		w.wants("its cache is gone", w.ask("s"), "b", 0, 0)
	})
	inWorld(t, "here a", func(w *world) {
		w.f.Room.Turns = 0
		w.livesOn("s", "a")
		w.box("a").away(syscall.ECONNREFUSED)
		if got := w.ask("s"); got.code != 503 || got.took > 0 {
			t.Error("no place to wait:", got)
		}
	})
}

// Until 2026-12-28 a page in a browser on a machine with a relay spent the machine's token at the boxes. Claude Code comes to the
// relay by a bridged socket too, with Anthropic's Host.
func TestARelayServesNoWebPage(t *testing.T) {
	_, address := someBoxes(t, func(_ http.ResponseWriter, in *http.Request) { _, _ = io.Copy(io.Discard, in.Body) })
	for _, c := range []struct {
		name, host, origin, site string
		want                     int
	}{
		{"Claude Code by a socket", "api.anthropic.com", "", "", http.StatusOK},
		{"another site's page", "", "https://page.example", "cross-site", http.StatusForbidden},
		{"a page whose name leads here", "page.example:31415", "http://page.example:31415", "", http.StatusForbidden},
	} {
		request, _ := http.NewRequest(http.MethodPost, address+"/v1/messages", strings.NewReader(`{"model":"claude-opus-4-8","messages":[]}`))
		request.Host = c.host
		for name, value := range map[string]string{"Origin": c.origin, "Sec-Fetch-Site": c.site} {
			if value != "" {
				request.Header.Set(name, value)
			}
		}
		answer, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = answer.Body.Close()
		if answer.StatusCode != c.want {
			t.Errorf("%s: status %d, want %d", c.name, answer.StatusCode, c.want)
		}
	}
}

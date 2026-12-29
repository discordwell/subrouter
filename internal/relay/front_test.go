package relay

import (
	"cmp"
	"context"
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

// Whatever keeps a box away for 40 seconds, its chat waits and goes on there, whether the front knew of it or this
// turn is the first to find out.
func TestAWarmChatWaitsForItsBox(t *testing.T) {
	is := func(way error) func(*fakeBox) { return func(b *fakeBox) { b.away(way) } }
	says := func(reply http.HandlerFunc) func(*fakeBox) { return func(b *fakeBox) { b.says(reply) } }
	for name, away := range map[string]func(b *fakeBox){
		"it refuses":                           is(syscall.ECONNREFUSED),
		"there is no way":                      is(syscall.EHOSTUNREACH),
		"this machine has no way":              is(syscall.ENETUNREACH),
		"nothing comes back":                   is(errSilent),
		"its connections break":                is(errBreaks),
		"it takes and never answers":           is(errTakes),
		"it reloads":                           says(refuses(ReasonDraining)),
		"it reaches no provider":               says(again("dns")),
		"it does not know our token for a bit": says(unauthorized),
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, "here a b", func(w *world) {
				w.livesOn("s", "a")
				a := w.box("a")
				for _, known := range []bool{false, true} {
					time.Sleep(quietAfter + second)
					away(a)
					time.AfterFunc(40*second, func() { a.says(nil); a.back() })
					if known {
						time.Sleep(15 * second)
					}
					w.wants(fmt.Sprintf("known %v", known), w.ask("s"), "a", 25*second, 71*second)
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

// When a chat leaves its box, a, that is away, and where it goes. The owner, 2026-12-25: "can we run them on another
// box without busting cache. If we can't, we should wait for an hour." So nothing moves it within the hour, whatever
// keeps its box away, and "a" stands where the box is back a minute before that.
func TestAChatLeavesABoxOnlyWhenItsCacheIsGone(t *testing.T) {
	const hour = 60 * minute
	is := func(way error, names ...string) func(w *world) {
		return func(w *world) {
			for _, name := range names {
				w.box(name).away(way)
			}
		}
	}
	silent := is(errSilent, "a")
	for _, c := range []struct {
		name  string
		boxes string
		play  func(w *world)
		want  string
		after time.Duration // since a went away, just after its last answer
		body  string
	}{
		{"b is there", "here a b", silent, "b", hour, ""},
		{"on a machine without accounts", "a b", silent, "b", hour, ""},
		{"it takes connections and never answers", "here a b", is(errTakes, "a"), "b", hour, ""},
		{"it is there and reaches no provider", "here a b", func(w *world) { w.box("a").says(again("dns")) }, "b", hour, ""},
		{"b has no room", "here a b", func(w *world) { silent(w); w.box("b").fills() }, "here", hour, ""},
		{"b is gone with it", "here a b", is(errSilent, "a", "b"), "here", hour, ""},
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
		{"a laptop with one box", "here a", silent, "here", hour, ""},
		{"it was back for one answer", "here a b", func(w *world) {
			silent(w)
			time.Sleep(40 * minute)
			w.box("a").back()
			time.Sleep(20 * second)
			w.wants("its box is back", w.ask("s"), "a", 0, 0)
			silent(w)
		}, "b", 100 * minute, ""},
		{"it asks for the short cache", "here a b", silent, "b", 5 * minute, short},
		{"the short one, and a text speaks of the long one", "here a b", silent, "b", 5 * minute, quoted},
		{"it asks for both", "here a b", silent, "b", hour, mixed},
		{"it asks for both, the short one first", "here a b", silent, "b", hour, mixedToo},

		{"this machine is offline", "here a b", func(w *world) { w.outside(syscall.ENETUNREACH); is(syscall.ENETUNREACH, "a", "b")(w) }, "a", 59 * minute, ""},
		{"a gateway refuses all, and the way to its box opens last", "here a b", func(w *world) {
			w.outside(syscall.ECONNREFUSED)
			is(syscall.ECONNREFUSED, "a", "b")(w)
			time.AfterFunc(58*minute, func() { w.outside(nil) })
			time.AfterFunc(58*minute+20*second, w.box("b").back)
		}, "a", 59 * minute, ""},
		{"a gateway refuses new connections and lets those to the other box pass", "here a b", func(w *world) {
			w.outside(syscall.ECONNREFUSED)
			is(syscall.ECONNREFUSED, "a")(w)
			w.box("b").meets(syscall.ECONNREFUSED)
			w.likes.Store("busy", "b")
			go func() { // with something to say on them, so that they stay open
				for range 88 {
					w.ask("busy")
					time.Sleep(40 * second)
				}
			}()
		}, "a", 59 * minute, ""},
		{"both are silent, and nothing tells that this machine is online", "a b", is(errSilent, "a", "b"), "a", 59 * minute, ""},
		{"the only box of a machine without accounts", "a", silent, "a", 59 * minute, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			inWorld(t, c.boxes, func(w *world) {
				w.livesOn("other", "a")
				w.livesOn("s", "a")
				w.likes.Store("s", "") // whom it asks now serves it
				at := time.Now()
				if c.want == "a" {
					time.AfterFunc(c.after, w.box("a").back)
				}
				c.play(w)
				// A turn that left on a dead connection may be running on a, and goes nowhere else.
				w.sends("other")
				time.Sleep(90 * second)
				body := cmp.Or(c.body, `{"model":"m"}`)
				w.asksUntil("s", c.want, "body", body)
				// A turn that waits looks up every 30 seconds at the latest, and one look in 30
				// seconds counts against b.
				if took := time.Since(at); took < c.after || took > c.after+2*minute {
					t.Errorf("it is served after %v, want %v", took, c.after)
				}
				for _, box := range w.boxes[strings.Count(c.boxes, "here"):] {
					if box.full.Load() && box.turns() > 0 {
						t.Error(box.name, "was asked, though the daemon here knows that it has no room")
					}
					box.back()
					box.says(nil)
				}
				time.Sleep(minute)
				w.wants("it stays where it went", w.ask("s", "body", body), c.want, 0, 0)
			})
		})
	}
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

// A silent box is looked for by one, however many wait for it: a gateway that refuses because there are too many
// connections gets few more. Once the box is back they all go on, and not all at one moment.
func TestASilentBoxIsNotStormed(t *testing.T) {
	inWorld(t, "here a", func(w *world) {
		const chats, silence = 200, 5 * minute
		a := w.box("a")
		for i := range chats {
			w.livesOn("s"+strconv.Itoa(i), "a")
		}
		a.away(syscall.ECONNREFUSED)
		before, proofs, first := a.dialed(), w.looks(), a.turns()
		var all []<-chan answer
		for i := range chats {
			all = append(all, w.sends("s"+strconv.Itoa(i)))
		}
		time.Sleep(silence)
		// A look asks twice, and each turn may have tried once itself.
		if dials := a.dialed() - before; dials > chats+3*int(silence/lookEvery) {
			t.Errorf("%d new connections in %v for %d turns", dials, silence, chats)
		}
		if n := w.looks() - proofs; n > 2*int(silence/countEvery) {
			t.Errorf("%d looks elsewhere in %v", n, silence)
		}
		a.back()
		for _, got := range all {
			if answer := <-got; answer.code != 200 || answer.took > silence+lookEvery+second {
				t.Fatal("it waited on after its box was back:", answer)
			}
		}
		at := map[time.Duration]bool{}
		for _, turn := range a.seen[first:] {
			at[turn.at] = true
		}
		if len(at) < chats/2 {
			t.Errorf("%d turns came to the box at %d moments", chats, len(at))
		}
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

// The words of a box reach the client when nobody takes its turn, and those of the daemon here before others', since it
// sees every account. The provider's own 403 to one request stands over what the others say, and waits for none of them.
func TestTheClientReadsWhatABoxSaid(t *testing.T) {
	spent := func(rw http.ResponseWriter, r *http.Request) { // the provider's own, which a box passes on
		rw.Header().Set(ReasonHeader, ReasonAccountLimit)
		rw.Header().Set("Retry-After", "7000")
		http.Error(rw, "usage limit reached", http.StatusTooManyRequests)
	}
	forbids := func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set(ReasonHeader, ReasonRefused)
		http.Error(rw, "not allowed", http.StatusForbidden)
	}
	rests := again("its account rests")
	type story struct {
		boxes, chat string // the warm one lives on a
		here, a, b  http.HandlerFunc
		want        string
		lives       string
	}
	stories := []story{
		{"here a b", "new", refuses(ReasonExhausted), refuses(ReasonLoginRefused), refuses(ReasonNoAccount), "503 refused: " + ReasonExhausted, ""},
		{"here a b", "new", spent, spent, nil, "200 b", "b"},
		{"a b", "warm", nil, spent, spent, "429 usage limit reached", "a"},
		{"a b", "warm", nil, spent, nil, "200 b", "b"},
		{"here a b", "warm", refuses(ReasonExhausted), forbids, rests, "403 not allowed", "a"},
		{"here a b", "new", rests, forbids, rests, "403 not allowed", ""},
		{"a b", "warm", nil, forbids, unauthorized, "403 not allowed", "a"},
	}
	for _, reason := range []string{ReasonExhausted, ReasonNoAccount, ReasonLoginRefused, ReasonLoginUnusable} {
		stories = append(stories, story{"here a b", "new", refuses(reason), refuses(reason), nil, "200 b", "b"})
	}
	for i, c := range stories {
		inWorld(t, c.boxes, func(w *world) {
			w.livesOn("warm", "a")
			for _, box := range w.boxes {
				box.says(map[string]http.HandlerFunc{"here": c.here, "a": c.a, "b": c.b}[box.name])
			}
			got := w.ask(c.chat)
			if fmt.Sprint(got.code, " ", got.text) != c.want || got.took > 0 || w.home(c.chat) != c.lives {
				t.Errorf("story %d: %v, and the chat lives on %q, want %q and %q", i, got, w.home(c.chat), c.want, c.lives)
			}
			if after := got.head.Get("Retry-After"); after != "" && after != "60" || got.head.Get(ReasonHeader) != "" && got.code >= 403 && got.code < 500 {
				t.Errorf("story %d: what only the front should read, or a wait that is too long: %v", i, got.head)
			}
		})
	}
	// Its last try begins in time and may end after it (2026-12-22).
	inWorld(t, "here a", func(w *world) {
		w.box("a").says(refuses(ReasonLoginRefused))
		for _, slow := range []time.Duration{0, 50 * second} {
			w.box("here").says(func(rw http.ResponseWriter, r *http.Request) {
				time.Sleep(slow)
				again("the Keychain is slow")(rw, r)
			})
			got := w.ask("s")
			if got.code != 502 || got.text != "not now: the Keychain is slow" || got.took < w.f.Wait || got.took > w.f.Wait+slow+second || got.head.Get(AgainHeader) != "" {
				t.Errorf("each try takes %v: %v %v", slow, got, got.head)
			}
		}
	})
}

// Once anything of a turn has left, its box may be running it, whatever failed
// after that, so only its client sends it again. One such turn was paid for twice
// (2026-12-22).
func TestATurnIsNotRunTwice(t *testing.T) {
	hangsUp := func(said string) func(*fakeBox, http.ResponseWriter, *http.Request) {
		return func(_ *fakeBox, rw http.ResponseWriter, _ *http.Request) {
			conn, _, _ := http.NewResponseController(rw).Hijack()
			_, _ = io.WriteString(conn, said)
			_ = conn.Close()
		}
	}
	resets := func(b *fakeBox, _ http.ResponseWriter, _ *http.Request) { b.cut(syscall.ECONNRESET) }
	for name, c := range map[string]struct {
		asks, works time.Duration // until the box asks for the turn's body, and for how long it has it
		breaks      func(b *fakeBox, rw http.ResponseWriter, r *http.Request)
		after       time.Duration
	}{
		"the line is closed at once":             {0, 0, hangsUp(""), 0},
		"it is closed as the answer begins":      {0, 0, hangsUp("HT"), 0},
		"the box asked for the turn's body late": {40 * second, 0, hangsUp(""), 40 * second},
		"it is reset at once":                    {0, 0, resets, 0},
		"it is reset while the box works on it":  {0, 20 * second, resets, 20 * second},
		"the box falls silent while it works":    {0, 0, func(b *fakeBox, _ http.ResponseWriter, r *http.Request) { b.cut(nil); <-r.Context().Done() }, minute},
	} {
		for _, chat := range []string{"warm", "new"} {
			for _, headers := range [][]string{nil, {"Idempotency-Key", "1"}} { // net/http takes that for a leave to send it again
				inWorld(t, "a", func(w *world) {
					w.livesOn("warm", "a")
					a, before := w.box("a"), w.box("a").turns()
					a.says(func(rw http.ResponseWriter, r *http.Request) {
						time.Sleep(c.asks)
						_, _ = io.Copy(io.Discard, r.Body)
						time.Sleep(c.works)
						c.breaks(a, rw, r)
					})
					got := w.ask(chat, headers...)
					time.Sleep(minute)
					if n := a.turns() - before; got.code != 502 || !strings.Contains(got.text, failedDuring) || got.took != c.after || n != 1 {
						t.Errorf("%s, a %s chat %v: %v, and the box got it %d times", name, chat, headers, got, n)
					}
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

// What must have its failure at once: Codex goes over to HTTPS when a socket is refused, and a request can ask not to
// be tried again. The first box that takes such a request has the last word on it.
func TestWhatNeverWaits(t *testing.T) {
	inWorld(t, "here a b", func(w *world) {
		w.livesOn("s", "a")
		a, here := w.box("a"), w.box("here")
		for name, change := range map[string]func(){
			"its box says later": func() { a.says(again("dns")) },
			"its box refuses":    func() { a.says(nil); a.away(syscall.ECONNREFUSED) },
		} {
			change()
			for range 2 {
				at := time.Now()
				response, conn, _ := w.upgrade("s")
				if conn.Close(); response.StatusCode != 502 || time.Since(at) > 0 {
					t.Errorf("%s, a socket: %d after %v", name, response.StatusCode, time.Since(at))
				}
				if got := w.ask("s", "X-Subrouter-No-Retry", "1"); got.code < 502 || got.took > 0 {
					t.Errorf("%s, a request that asks for no second try: %v", name, got)
				}
			}
			a.back()
			time.Sleep(10 * second)
		}
		if n := here.turns() + w.box("b").turns(); n != 1 {
			t.Error("other boxes were asked for a warm chat")
		}
		a.says(unauthorized)
		w.likes.Store("new", "a")
		w.wants("a request that no box took yet", w.ask("new", "X-Subrouter-No-Retry", "true"), "here", 0, 0)
		a.says(nil)
		for _, reply := range []http.HandlerFunc{again("dns"), refuses(ReasonExhausted)} {
			here.says(reply)
			if got := w.ask("another", "X-Subrouter-No-Retry", "yes"); got.code < 502 || got.text == "" || got.took > 0 {
				t.Error("one that a box has refused:", got)
			}
		}
	})
}

// Something else answers at the address of a chat's box, and its certificate is another one. That is no outage: the
// turn gets this machine's token to nobody, and the chat hears of it at once until its cache is gone.
func TestAnotherCertificateIsNoOutage(t *testing.T) {
	inOneWorld(t, "here a b", []string{"a", "b"}, func(w *world) {
		w.livesOn("s", "a")
		a := w.box("a")
		a.cert, _ = certificate()
		a.cut(syscall.ECONNRESET)
		for range 3 {
			if got := w.ask("s"); got.code != 502 || !strings.Contains(got.text, "certificate") || got.took > 0 {
				t.Error(got)
			}
			time.Sleep(19 * minute) // it would be gone by then
		}
		w.likes.Store("new", "a")
		w.wants("a new chat", w.ask("new"), "here", 0, 0)
		w.likes.Store("s", "")
		time.Sleep(4 * minute)
		if w.wants("its cache is gone", w.ask("s"), "b", 0, 0); a.turns() != 1 {
			t.Error("a turn went to whoever answers there")
		}
	})
}

// Until 2026-12-28 a page in a browser on a machine with a relay spent the machine's token at the boxes. Claude Code
// comes to the relay by a bridged socket too, with Anthropic's Host.
func TestARelayServesNoWebPage(t *testing.T) {
	inWorld(t, "a", func(w *world) {
		for name, c := range map[string]struct {
			host, header, value string
			want                int
		}{
			"Claude Code by a socket":      {"api.anthropic.com", "X-Any", "", http.StatusOK},
			"another site's page":          {"127.0.0.1:31415", "Sec-Fetch-Site", "cross-site", http.StatusForbidden},
			"a page whose name leads here": {"page.example:31415", "Origin", "http://page.example:31415", http.StatusForbidden},
		} {
			r := w.request(w.Context(), "s", c.header, c.value)
			r.Host = c.host
			answer, err := w.client.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			if answer.Body.Close(); answer.StatusCode != c.want {
				t.Errorf("%s: status %d, want %d", name, answer.StatusCode, c.want)
			}
		}
	})
}

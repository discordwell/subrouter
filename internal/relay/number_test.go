package relay

import (
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// A turn goes out just as its connection dies, and the box never gets it. That
// was so for 24 of 25 such turns (2026-12-22), and each cost three minutes.
func TestATurnThatNeverCameIsSentAgain(t *testing.T) {
	for _, chat := range []string{"warm", "new"} {
		inWorld(t, "a", func(w *world) {
			w.livesOn("warm", "a")
			a := w.box("a")
			a.cut(nil)
			if got := w.ask(chat); got.code != 200 || got.took != askAfter || a.runs() != 2 || a.questions() != 1 {
				t.Errorf("a %s chat: %v, and the box ran %d turns and was asked %d times", chat, got, a.runs()-1, a.questions())
			}
		})
	}
}

// A request without a body, such as the list of models, is numbered too.
func TestARequestWithoutABodyIsSentAgain(t *testing.T) {
	inWorld(t, "a", func(w *world) {
		w.livesOn("s", "a")
		w.box("a").cut(nil)
		r := w.request(w.Context(), "s", "path", "/v1/models")
		r.Method, r.Body, r.ContentLength = http.MethodGet, http.NoBody, 0
		at := time.Now()
		response, err := w.client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if text, _ := io.ReadAll(response.Body); string(text) != "a" || time.Since(at) != askAfter {
			t.Errorf("%d %q after %v", response.StatusCode, text, time.Since(at))
		}
	})
}

// The network was away for longer than that. The turn asks when its box is back,
// and does not end while nobody can say what became of it.
func TestATurnThatNeverCameWaitsForItsBox(t *testing.T) {
	inWorld(t, "here a b", func(w *world) {
		w.livesOn("s", "a")
		a := w.box("a")
		a.away(errSilent)
		time.AfterFunc(3*minute, a.back)
		w.wants("after three minutes", w.ask("s"), "a", 3*minute, 3*minute+13*second)
		a.away(errSilent)
		a.deaf.Store(1)
		time.AfterFunc(3*minute, a.back)
		w.wants("and the first question is lost too", w.ask("s"), "a", 3*minute, 4*minute)
		if a.runs() != 3 || w.box("b").turns()+w.box("here").turns() != 1 {
			t.Errorf("the box ran %d turns, and others were asked", a.runs())
		}
	})
}

// The box goes on answering other chats while the connection of one turn is dead.
// That says nothing about this turn.
func TestAnswersToOtherChatsSayNothingOfATurn(t *testing.T) {
	inWorld(t, "a", func(w *world) {
		w.livesOn("s", "a")
		time.Sleep(quietAfter + second) // so that a new chat looks first, and opens a connection
		w.box("a").cut(nil)
		sent, others := w.sends("s"), 0
		for {
			select {
			case got := <-sent:
				if w.wants("a turn on a dead connection", got, "a", askAfter, askAfter+second); others < 3 {
					t.Errorf("only %d other turns were answered meanwhile", others)
				}
				return
			default:
				if got := w.ask(fmt.Sprint("other", others)); got.code == 200 && got.took < askAfter {
					others++
				}
				time.Sleep(second)
			}
		}
	})
}

// The box said that it does not have a turn, and then it comes after all. The
// front has sent it again by then, so the first one must not run.
func TestALateTurnDoesNotRun(t *testing.T) {
	inWorld(t, "a", func(w *world) {
		w.livesOn("s", "a")
		a := w.box("a")
		goOn := a.stall()
		w.wants("sent again", w.ask("s"), "a", askAfter, askAfter)
		goOn()
		time.Sleep(minute)
		if a.lates() != 1 || a.runs() != 2 {
			t.Errorf("%d turns came late and the box ran %d, want 1 and 2", a.lates(), a.runs())
		}
	})
}

// The box has the turn, and the connection to it dies. Nobody else runs it, and
// the client hears of it: after a minute while it runs, and sooner once the box
// has written an answer that is lost.
func TestATurnWhoseNoIsLostIsSentAgain(t *testing.T) {
	inWorld(t, "a", func(w *world) {
		w.livesOn("s", "a")
		a := w.box("a")
		goOn := a.stall()
		a.mute.Store(true)
		time.AfterFunc(20*second, goOn)
		w.wants("the box took the turn back, and nobody heard it", w.ask("s"), "a", 20*second, 22*second)
		if a.lates() != 1 || a.runs() != 2 {
			t.Errorf("%d turns came late and the box ran %d, want 1 and 2", a.lates(), a.runs())
		}
	})
}

func TestATurnThatRunsIsNotSentAgain(t *testing.T) {
	for _, c := range []struct {
		runs time.Duration
		took [2]time.Duration
	}{{3 * minute, [2]time.Duration{minute, minute}}, {second, [2]time.Duration{15 * second, 15 * second}}, {20 * second, [2]time.Duration{45 * second, 45 * second}}} {
		inWorld(t, "a", func(w *world) {
			w.livesOn("s", "a")
			a := w.box("a")
			a.says(func(rw http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				a.cut(nil)
				time.Sleep(c.runs)
				_, _ = io.WriteString(rw, "a")
			})
			got := w.ask("s")
			if got.code != 502 || got.took < c.took[0] || got.took > c.took[1] || a.runs() != 2 || a.questions() == 0 {
				t.Errorf("a turn that runs for %v: %v after %d questions, and the box ran %d", c.runs, got, a.questions(), a.runs()-1)
			}
			time.Sleep(c.runs)
			a.says(nil)
			w.wants("the client's next try", w.ask("s"), "a", 0, 0)
		})
	}
}

// A box that is slow is asked a few times, less and less often, and its answer
// comes over the connection that the turn went out on.
func TestASlowAnswerIsWaitedFor(t *testing.T) {
	for _, slow := range []time.Duration{40 * second, 90 * second, 6 * minute} {
		inWorld(t, "a", func(w *world) {
			w.livesOn("s", "a")
			a := w.box("a")
			a.says(func(rw http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				time.Sleep(slow)
				_, _ = io.WriteString(rw, "a")
			})
			w.wants(fmt.Sprint("after ", slow), w.ask("s"), "a", slow, slow)
			if most := 4 + int(slow/longestPause); a.runs() != 2 || a.questions() > most || a.questions() < 2 {
				t.Errorf("the box ran %d turns and was asked %d times in %v", a.runs()-1, a.questions(), slow)
			}
		})
	}
}

// Only the process that the turn went to can say that it never came. An older box
// doesn't know the question, and one that was restarted doesn't know the answer.
// Then all is as it was before there was a question.
func TestInDoubtATurnIsNotSentAgain(t *testing.T) {
	for name, change := range map[string]func(a *fakeBox){
		"a box of an older build":      func(a *fakeBox) { a.turnsOf.Store(nil) },
		"a new process took over":      func(a *fakeBox) { a.turnsOf.Store(NewNumbers()) },
		"it has forgotten some number": func(a *fakeBox) { a.turnsOf.Load().forgot = time.Now() },
		"it can't keep one more":       func(a *fakeBox) { a.turnsOf.Load().max = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, "a", func(w *world) {
				a := w.box("a")
				if strings.Contains(name, "older") {
					change(a)
					a.cut(syscall.ECONNRESET)
				}
				w.livesOn("s", "a")
				w.livesOn("s", "a")
				change(a)
				before := a.turns()
				a.cut(nil)
				if got := w.ask("s"); got.code != 502 || got.took != minute || !strings.Contains(got.text, failedDuring) || a.turns() != before {
					t.Errorf("%v, and %d more turns came to the box", got, a.turns()-before)
				}
			})
		})
	}
}

// The box took the turn and has been away ever since. Whatever others would say,
// the client reads that the turn may have run.
func TestTheClientReadsThatItsTurnMayHaveRun(t *testing.T) {
	inWorld(t, "here a b", func(w *world) {
		w.livesOn("s", "a")
		a := w.box("a")
		a.says(func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			a.away(errSilent)
			<-r.Context().Done()
		})
		if got := w.ask("s"); got.code != 502 || !strings.Contains(got.text, failedDuring) || got.took != DefaultWait || a.runs() != 2 || w.box("b").turns() > 0 {
			t.Errorf("%v, and the box ran %d turns", got, a.runs()-1)
		}
	})
}

// A number is between the front and the box.
func TestANumberIsForOneSending(t *testing.T) {
	inWorld(t, "a", func(w *world) {
		seen := map[string]bool{}
		for range 5 {
			got := w.ask("s")
			number := w.box("a").seen[len(w.box("a").seen)-1].head.Get(NumberHeader)
			if len(number) < 20 || seen[number] {
				t.Errorf("the number %q", number)
			}
			seen[number] = true
			for name := range got.head {
				if strings.HasPrefix(name, "X-Subrouter") {
					t.Error("the client is told", name)
				}
			}
		}
	})
}

// A long body on a thin line is no lost turn. It is one once nothing more of it
// comes.
func TestATurnThatIsStillComing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := NewNumbers()
		has := func() string { return n.Has(n.Worker() + " a 60000") }
		n.Come("a")
		time.Sleep(20 * second)
		if got := has(); got != hasRuns {
			t.Error("the box decides before it reads the body, and says", got)
		}
		for range 20 {
			n.Part("a")
			time.Sleep(3 * second)
			if got := has(); got != hasRuns {
				t.Fatal("its body is coming, and the box says", got)
			}
		}
		time.Sleep(3 * second)
		if got := has(); got != hasNot || n.Begin("a") {
			t.Error("nothing more came for 6 seconds, and the box says", got)
		}
	})
}

// Whatever comes and is asked for in whatever order: a box never says "no" of a
// turn that it had, and never runs one of which it said "no". With a small
// memory it says "unknown" more often, and nothing worse.
func TestNoIsNeverWrong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for seed := range uint64(300) {
			random := rand.New(rand.NewPCG(seed, 1))
			n := NewNumbers()
			n.max = 1 + random.IntN(12)
			type turn struct {
				sent                      time.Time
				head, came, ended, denied bool
			}
			turns, words := []*turn{}, map[string]int{}
			for range 200 {
				time.Sleep(time.Duration(random.IntN(40_000)) * time.Millisecond)
				if len(turns) == 0 || random.IntN(3) == 0 {
					turns = append(turns, &turn{sent: time.Now()})
				}
				i := len(turns) - 1 - random.IntN(min(len(turns), 8))
				it, id := turns[i], fmt.Sprint("n", i)
				switch random.IntN(5) {
				case 0:
					if time.Since(it.sent) < 2*silentAfter && !it.head { // no system tries for longer
						n.Come(id)
						it.head = true
					}
				case 1:
					if it.head && !it.came {
						n.Part(id)
					}
				case 2:
					if !it.head || it.came || it.ended {
						continue
					}
					if it.came = n.Begin(id); it.came && it.denied {
						t.Fatalf("seed %d: %s runs, and the box had said that it does not have it", seed, id)
					}
				case 3:
					if it.head {
						n.End(id)
						it.ended = true
					}
				case 4:
					word := n.Has(fmt.Sprint(n.Worker(), " ", id, " ", time.Since(it.sent).Milliseconds()))
					words[word]++
					if word == hasNot && it.came {
						t.Fatalf("seed %d: the box says that it does not have %s, which runs", seed, id)
					}
					it.denied = it.denied || word == hasNot
				}
				if len(n.at) > n.max {
					t.Fatalf("seed %d: %d numbers are kept, and %d fit", seed, len(n.at), n.max)
				}
			}
			if seed == 0 && len(words) < 2 {
				t.Error("it says one thing only:", words)
			}
		}
		n := NewNumbers()
		for _, question := range []string{"", "x", n.Worker(), n.Worker() + " a", n.Worker() + " a b", n.Worker() + " a -5", "other a 5", n.Worker() + " a 3600000"} {
			if got := n.Has(question); got != hasDoubt {
				t.Errorf("asked %q it says %q", question, got)
			}
		}
		if got := n.Has(n.Worker() + " a 5"); got != hasNot {
			t.Error("asked for one that never came:", got)
		}
	})
}

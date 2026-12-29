package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/pieces"
	"github.com/discordwell/subrouter/internal/relay"
)

const (
	bodyMemoryTurns = 6
	bodyMemoryBytes = 4 << 20
)

func liveHeap() int64 {
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return int64(stats.HeapAlloc)
}

// stagedUpstream reads each turn's body and drops it, stops before its answer,
// and stops again in the middle of it. While refusing is on, refuse answers a
// request instead.
type stagedUpstream struct {
	refuse         func(http.ResponseWriter)
	refusing       atomic.Bool
	refused        atomic.Int32
	arrived        atomic.Int32
	answer, finish chan struct{}
	// startAnswers and endAnswers let every turn past the two stops.
	startAnswers, endAnswers func()
}

func newStagedUpstream() *stagedUpstream {
	answer, finish := make(chan struct{}), make(chan struct{})
	return &stagedUpstream{answer: answer, finish: finish,
		startAnswers: sync.OnceFunc(func() { close(answer) }), endAnswers: sync.OnceFunc(func() { close(finish) })}
}

func (u *stagedUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	if u.refusing.Load() {
		u.refused.Add(1)
		u.refuse(w)
		return
	}
	u.arrived.Add(1)
	<-u.answer
	w.Header().Set("Content-Type", "text/event-stream")
	if target := r.Header.Get(remotePoolTargetAccountHeader); target != "" {
		w.Header().Set(subrouterAccountHeader, target)
	}
	_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\"}\n\n"+
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n")
	_ = http.NewResponseController(w).Flush()
	<-u.finish
	_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
}

// inPieces has a front bring the turn.
func inPieces(r *http.Request, body string) {
	list := pieces.Cut([]byte(body))
	r.Header.Set(relay.ReachesHeader, "")
	r.Header.Set(relay.PackedHeader, fmt.Sprint(relay.PackedZstd, " ", len(body)))
	r.Header.Set(relay.PiecesHeader, list.String())
	r.Body, r.ContentLength = pieces.NewParcel(list, []byte(body)), -1
}

// openTurn sends a Claude turn and returns once its answer has started.
func openTurn(t *testing.T, rig *holdRig, sessionID, body string, brought ...func(*http.Request, string)) *http.Response {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, rig.daemon.URL+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Error(err)
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+holdTestProxyToken)
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-Session", sessionID)
	for _, by := range brought {
		by(req, body)
	}
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		t.Error(err)
		return nil
	}
	return resp
}

func claudeTurnOf(size int) string {
	return `{"model":"claude-opus-5-5","max_tokens":16,"messages":[{"role":"user","content":"` + strings.Repeat("a", size) + `"}]}`
}

// peerInFront is a peer whose turns turns answers and whose usage and health
// box answers.
func peerInFront(t *testing.T, box *contractBox, turns http.Handler) *RemotePool {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/messages" {
			turns.ServeHTTP(w, r)
			return
		}
		box.serve(w, r)
	}))
	t.Cleanup(srv.Close)
	return NewRemotePool(srv.URL, "", "")
}

// A 2 GB box went to swap with 130 turns open, because each kept its request
// two times over until the last byte of its answer (PATCHES §152). A turn
// keeps its body once while it may still have to be sent again, and not at all
// once the client's answer has started.
func TestATurnKeepsItsBodyOnceAndOnlyUntilItsAnswerStarts(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: eight times it fills the memory and measures it")
	}
	throttled := func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "3")
		http.Error(w, `{"type":"error","error":{"type":"rate_limit_error","message":"Rate limit exceeded"}}`, http.StatusTooManyRequests)
	}
	unavailable := func(w http.ResponseWriter) { http.Error(w, "bad gateway", http.StatusBadGateway) }
	for _, c := range []struct {
		name            string
		public, atAPeer bool
		refuse          func(http.ResponseWriter)
		waiting         func(rig *holdRig, upstream *stagedUpstream) bool
		brought         []func(*http.Request, string)
		later           float64 // of the bodies there is room for beside the turns
	}{
		{name: "sent to a peer from the public listener", public: true, atAPeer: true},
		{name: "served here from the public listener", public: true},
		{name: "sent to a peer from the private listener", atAPeer: true},
		{name: "served here from the private listener"},
		{name: "brought by a front in pieces", public: true, brought: []func(*http.Request, string){inPieces}, later: 1},
		// 2026-12-27: what had no room any more stayed in memory all the same until its answer had ended.
		{name: "brought in pieces, with room for one", public: true, brought: []func(*http.Request, string){inPieces}, later: 1.0 / bodyMemoryTurns},
		{name: "waiting out a 429", public: true, refuse: throttled,
			waiting: func(_ *holdRig, upstream *stagedUpstream) bool { return upstream.refused.Load() > 0 }},
		{name: "held after a 502", refuse: unavailable,
			waiting: func(rig *holdRig, _ *stagedUpstream) bool {
				return rig.countLog("proxy hold started") == bodyMemoryTurns
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			upstream := newStagedUpstream()
			upstream.refuse = c.refuse
			upstream.refusing.Store(c.refuse != nil)
			budget := &bodyBudget{limit: 1 << 30, help: int64(c.later * bodyMemoryTurns * (bodyMemoryBytes + 1<<10))}
			opts := holdRigOptions{
				public: c.public, hold: waitsFor(time.Minute), keepAlive: true,
				upstream: upstream.ServeHTTP, bodies: budget,
			}
			for i := range 3 {
				opts.accounts = append(opts.accounts, accounts.Account{ID: fmt.Sprintf("a%d@example.com", i),
					Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok"})
			}
			if c.atAPeer {
				opts.peers = []*RemotePool{peerInFront(t, newContractBox(t, eligibleBoxAccount("acct-a")), upstream)}
				opts.exhausted, opts.upstream = true, noLocalUpstream(t)
			}
			rig := newHoldRig(t, opts)
			t.Cleanup(func() { upstream.startAnswers(); upstream.endAnswers() })
			body := claudeTurnOf(bodyMemoryBytes)
			bodies := slices.Repeat([]string{body}, bodyMemoryTurns)
			if c.brought != nil {
				for i := range bodies {
					bodies[i] = chatOf(pictures(uint64(i), bodyMemoryBytes))
				}
				body = bodies[0]
				// The packer is one for the process, and no turn's.
				_, _ = io.Copy(io.Discard, pieces.NewParcel(pieces.Cut([]byte(body)), []byte(body)))
			}
			base := liveHeap()
			bodiesKept := func(phase string, atMost float64) {
				t.Helper()
				kept := float64(liveHeap()-base) / bodyMemoryTurns / float64(len(body))
				t.Logf("%s: %.2f bodies for each open turn", phase, kept)
				if kept > atMost {
					t.Errorf("%s: %.2f bodies in memory for each open turn, want at most %.2f", phase, kept, atMost)
				}
			}

			var done sync.WaitGroup
			var streaming atomic.Int32
			for i := range bodyMemoryTurns {
				done.Go(func() {
					resp := openTurn(t, rig, fmt.Sprintf("session-%d", i), bodies[i], c.brought...)
					if resp != nil && resp.StatusCode != http.StatusOK {
						t.Errorf("status = %d, want 200", resp.StatusCode)
					}
					streaming.Add(1)
					if resp != nil {
						_, _ = io.Copy(io.Discard, resp.Body)
						resp.Body.Close()
					}
				})
			}
			if c.refuse != nil {
				waitFor(t, "every turn to wait in the daemon", func() bool {
					return budget.status()["turns"] == bodyMemoryTurns && c.waiting(rig, upstream)
				})
				upstream.refusing.Store(false)
				bodiesKept("refused, not sent again yet", 1.25)
			}
			waitFor(t, "every turn to reach the upstream", func() bool { return upstream.arrived.Load() == bodyMemoryTurns })
			bodiesKept("sent, no answer yet", 1.25)
			upstream.startAnswers()
			waitFor(t, "every answer to start", func() bool { return streaming.Load() == bodyMemoryTurns })
			bodiesKept("answer under way", c.later+0.25)
			budget.leaves()
			bodiesKept("answer under way in a worker that leaves", 0.25)
			runtime.KeepAlive(bodies)
			if status := budget.status(); status["turns"] != 0 || status["kept_bytes"] != 0 {
				t.Errorf("with every answer under way the budget still counts %v", status)
			}
			upstream.endAnswers()
			done.Wait()
		})
	}
}

// Turns that wait for an answer may keep so much and no more. One past the
// limit is told to come back, and a peer daemon is told in a way that does not end
// the chat's hold. Room comes back as answers start.
func TestATurnGivesBackWhatEachOfItsBodiesTook(t *testing.T) {
	budget := &bodyBudget{limit: 1 << 20}
	for _, stated := range []bool{true, false} { // whether the client said how long its body is
		turn := &turnBodies{budget: budget}
		if stated && !turn.reserve(10) {
			t.Fatal("there is no room for ten bytes")
		}
		turn.keep(make([]byte, 10))
		turn.keep(make([]byte, 30)) // the same with another model
		turn.release()
		if status := budget.status(); status["turns"] != 0 || status["kept_bytes"] != 0 {
			t.Errorf("stated %v: after the turn %v are kept", stated, status)
		}
	}
}

func TestWaitingTurnsKeepNoMoreThanTheLimit(t *testing.T) {
	const size = 1 << 20
	upstream := newStagedUpstream()
	budget := &bodyBudget{limit: 2*size + 4096}
	rig := newHoldRig(t, holdRigOptions{public: true, upstream: upstream.ServeHTTP, bodies: budget, keepAlive: true})
	t.Cleanup(func() { upstream.startAnswers(); upstream.endAnswers() })
	body := claudeTurnOf(size)
	var turns sync.WaitGroup
	send := func(sessionID string) {
		turns.Go(func() {
			resp := openTurn(t, rig, sessionID, body)
			if resp == nil {
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("turn %s: status = %d, want 200", sessionID, resp.StatusCode)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
		})
	}
	send("first")
	send("second")
	waitFor(t, "two turns to wait", func() bool { return budget.status()["turns"] == 2 })

	resp, answer, err := rig.send(t, context.Background(), "/v1/messages", body, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "5" ||
		resp.Header.Get(subrouterReasonHeader) != "request_memory_full" || !strings.Contains(answer, "send it again") {
		t.Fatalf("over the limit: status %d, headers %v, body %q; want a 503 that says when to send it again", resp.StatusCode, resp.Header, answer)
	}
	resp, _, err = rig.send(t, context.Background(), "/v1/messages", body, http.Header{remotePoolHopHeader: {"1"}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get(remotePoolTransientHeader) == "" {
		t.Fatalf("a daemon that passes a turn on is told %d %v, want that this passes", resp.StatusCode, resp.Header)
	}

	upstream.startAnswers()
	waitFor(t, "the answers to start", func() bool { return budget.status()["kept_bytes"] == 0 })
	send("third")
	upstream.endAnswers()
	turns.Wait()
}

func TestABodyLargerThanTheLimitIsServedAlone(t *testing.T) {
	rig := newHoldRig(t, holdRigOptions{public: true, upstream: answerOK, bodies: &bodyBudget{limit: 1024}})
	resp, _, err := rig.send(t, context.Background(), "/v1/messages", claudeTurnOf(64<<10), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: nothing else was in memory, and the turn would be refused for ever", resp.StatusCode)
	}
}

// Two workers run side by side in an update, on a machine that has memory for one. A worker
// takes less while the machine is short, and refuses no turn for it.
func TestAWorkerTakesLessWhereTheMachineIsShort(t *testing.T) {
	const most = 6 << 30
	was := debug.SetMemoryLimit(most)
	t.Cleanup(func() { debug.SetMemoryLimit(was) })
	left := int64(8 << 30)
	lifecycle := NewLifecycle()
	lifecycle.FollowMemory(10<<30, func() int64 { return left })
	server := Server{Lifecycle: lifecycle}
	turn := func() (limit, room int64) {
		lifecycle.bodies.machine.asked = time.Time{} // a second later
		bodies := &turnBodies{budget: server.bodyBudget()}
		if !bodies.reserve(1 << 30) {
			t.Error("a turn is refused with", left>>20, "MiB left")
		}
		bodies.keep(nil)
		bodies.release()
		return debug.SetMemoryLimit(-1), lifecycle.bodies.help
	}
	plenty, room := turn()
	left = 3 << 30
	short, less := turn()
	left = 0 // nobody can say
	if same, _ := turn(); same != short {
		t.Error("the limit went from", short, "to", same, "for nothing")
	}
	left = 1
	if least, _ := turn(); least < most/8 || least > short {
		t.Error("with nothing left the limit is", least)
	}
	left = 8 << 30
	if again, roomAgain := turn(); plenty != most || short >= plenty || less >= room || again != most || roomAgain != room {
		t.Error("the limit was", plenty, "then", short, "then", again, "and the room", room, less, roomAgain)
	}
}

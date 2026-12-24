package proxy

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// PATCHES §132: a quiet peer gets a health check first. One that fails it is skipped at once and for peerSkipFor,
// and no turn is held for it; one that answers is used as before.

// silentEdgeHeaderTimeout stands in for the forward's 30 s header timeout, so
// a turn sent into a stopped edge shows as this long.
const silentEdgeHeaderTimeout = 3 * time.Second

// stoppedPeer is a peer behind an edge that takes each connection
// and never answers, as a stopped box's URL did for 60 s and more.
func stoppedPeer(t *testing.T) *wakeBox {
	t.Helper()
	w := newWakeBox(t, blackholing)
	w.pool.client.Transport.(*http.Transport).ResponseHeaderTimeout = silentEdgeHeaderTimeout
	return w
}

// forgetFailedCheck moves the last failed check back past peerSkipFor, and
// ends the breaker's cooldown that a second failed check opened with it, as
// the clock would: both last remotePoolCooldown.
func forgetFailedCheck(p *RemotePool) {
	p.health.mu.Lock()
	p.health.downAt = p.health.downAt.Add(-peerSkipFor - time.Second)
	p.health.mu.Unlock()
	bringBack(&atomic.Bool{}, []*RemotePool{p})
}

// edgeLines counts the health checks and the turns a stopped edge took. A
// usage read sits there too, and is neither.
func edgeLines(w *wakeBox) (checks, posts int) {
	for _, line := range w.silentLines() {
		switch {
		case strings.HasPrefix(line, "GET /_subrouter/health"):
			checks++
		case strings.HasPrefix(line, http.MethodPost):
			posts++
		}
	}
	return checks, posts
}

// wakeBox is a peer whose daemon is up only while its flag file exists.
// stopped says what the peer does meanwhile.
type wakeBox struct {
	box     *contractBox
	pool    *RemotePool
	flag    string
	dir     string
	health  atomic.Int64 // health checks the daemon answered
	refused atomic.Int64 // dials a refusing peer turned away
	mu      sync.Mutex
	silent  []string // request lines a stopped edge took and never answered
	stopped string
}

const (
	// refusing: nothing listens; every dial is refused.
	refusing = "refusing"
	// blackholing: an edge takes the connection and never answers, as a
	// stopped box's URL did for 40 s and more.
	blackholing = "blackholing"
)

func newWakeBox(t *testing.T, stopped string) *wakeBox {
	t.Helper()
	box := newContractBox(t, eligibleBoxAccount("acct-a"))
	w := newWakeBoxServing(t, stopped, http.HandlerFunc(box.serve))
	w.box = box
	return w
}

// newWakeBoxServing is newWakeBox in front of another daemon: daemon answers
// everything but the health check.
func newWakeBoxServing(t *testing.T, stopped string, daemonHandler http.Handler) *wakeBox {
	t.Helper()
	dir, err := os.MkdirTemp("", "wake")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	w := &wakeBox{flag: filepath.Join(dir, "up"), dir: dir, stopped: stopped}
	daemon := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_subrouter/health" {
			w.health.Add(1)
			_, _ = io.WriteString(rw, `{"ok":true}`)
			return
		}
		daemonHandler.ServeHTTP(rw, r)
	}))
	t.Cleanup(daemon.Close)
	target := daemon.URL
	if stopped == blackholing {
		target = "http://" + w.edge(t, daemon.Listener.Addr().String())
	}
	w.pool = NewRemotePool(target, wakeTestPeerToken, "").WithName("box")
	// Test-sized: a check of the stopped edge costs this, not 3 s.
	w.pool.health.probeTimeout = 300 * time.Millisecond
	transport := w.pool.client.Transport.(*http.Transport)
	transport.DisableKeepAlives = true
	if stopped == refusing {
		dial := transport.DialContext
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if !w.up() {
				w.refused.Add(1)
				return nil, refusedFailure()
			}
			return dial(ctx, network, addr)
		}
	}
	return w
}

func (w *wakeBox) up() bool {
	_, err := os.Stat(w.flag)
	return err == nil
}

// edge is the box's URL at its provider: while the box is stopped it takes
// each connection, reads the request line and never answers; once up it
// passes the connection to the daemon.
func (w *wakeBox) edge(t *testing.T, daemon string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				if !w.up() {
					line, _ := bufio.NewReader(conn).ReadString('\n')
					w.mu.Lock()
					w.silent = append(w.silent, strings.TrimSpace(line))
					w.mu.Unlock()
					_, _ = io.Copy(io.Discard, conn)
					return
				}
				upstream, err := net.Dial("tcp", daemon)
				if err != nil {
					return
				}
				defer upstream.Close()
				go func() { _, _ = io.Copy(upstream, conn) }()
				_, _ = io.Copy(conn, upstream)
			}()
		}
	}()
	return listener.Addr().String()
}

// start brings the box up.
func (w *wakeBox) start(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(w.flag, nil, 0o600); err != nil {
		t.Error(err)
	}
}

func (w *wakeBox) silentLines() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.silent...)
}

// wakeTurn is one Claude Code model turn of its own session.
func wakeTurn(rig *holdRig, session string) heldTurn {
	req, _ := http.NewRequest(http.MethodPost, rig.daemon.URL+"/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+holdTestProxyToken)
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-Session", session)
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		return heldTurn{status: -1, body: err.Error()}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return heldTurn{resp.StatusCode, string(body)}
}

func wakeRig(t *testing.T, w *wakeBox, deadline time.Duration) (*holdRig, *HoldPolicy) {
	t.Helper()
	policy := holdTestPolicy(deadline)
	rig := newHoldRig(t, holdRigOptions{hold: policy, upstream: noLocalUpstream(t), exhausted: true, peers: []*RemotePool{w.pool}})
	return rig, policy
}

const wakeTestPeerToken = "peer-wake-test-s3cr3t"

func timedTurn(rig *holdRig, session string) (heldTurn, time.Duration) {
	started := time.Now()
	got := wakeTurn(rig, session)
	return got, time.Since(started)
}

// The case a router box met when the other router box was stopped: its own
// accounts cannot serve the turn, and its one peer is stopped. The turn gets
// its 503 within the check's bound instead of the header timeout, is not held,
// and nothing is sent where it would sit unanswered. The next turns skip the
// peer without a check until peerSkipFor has passed, and once the peer
// answers a check it serves as before.
func TestAPeerThatDoesNotAnswerIsSkippedAtOnce(t *testing.T) {
	w := stoppedPeer(t)
	rig, policy := wakeRig(t, w, 20*time.Second)

	got, took := timedTurn(rig, "first")
	rig.settle(t, 1)
	logs := rig.logs.String()
	t.Logf("first turn: %d after %s", got.status, took.Round(time.Millisecond))
	if got.status != http.StatusServiceUnavailable || took > silentEdgeHeaderTimeout/2 {
		t.Fatalf("the first turn got %d after %s; want the 503 within the check's bound, not the header timeout or a hold; logs:\n%s",
			got.status, took, logs)
	}
	if checks, posts := edgeLines(w); checks != 1 || posts != 0 {
		t.Fatalf("the stopped edge got %q; want one health check and no turn", w.silentLines())
	}
	if !strings.Contains(logs, `msg="remote pool forward failed" remote=box`) || !strings.Contains(logs, "health_check_failed=true skipped_for=30s") {
		t.Fatalf("no line says the peer failed its check and is skipped; logs:\n%s", logs)
	}

	got, took = timedTurn(rig, "second")
	rig.settle(t, 1)
	t.Logf("second turn: %d after %s", got.status, took.Round(time.Millisecond))
	if checks, posts := edgeLines(w); got.status != http.StatusServiceUnavailable || took > time.Second || checks != 1 || posts != 0 {
		t.Fatalf("a turn within peerSkipFor got %d after %s and the edge %q; want the 503 at once and no new check",
			got.status, took, w.silentLines())
	}
	if !strings.Contains(rig.logs.String(), `msg="remote pool peer skipped; a health check found it down" remote=box`) {
		t.Fatalf("no line says the turn skipped the peer; logs:\n%s", rig.logs.String())
	}

	forgetFailedCheck(w.pool)
	timedTurn(rig, "third")
	rig.settle(t, 1)
	if checks, posts := edgeLines(w); checks != 2 || posts != 0 {
		t.Fatalf("past peerSkipFor the edge got %q; want a second check", w.silentLines())
	}

	forgetFailedCheck(w.pool)
	if err := os.WriteFile(w.flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got, _ = timedTurn(rig, "back")
	rig.settle(t, 1)
	if got.status != http.StatusOK || !strings.Contains(got.body, "msg_box") || w.health.Load() != 1 {
		t.Fatalf("once up, the peer got %d %q after %d answered checks; want its 200 after one", got.status, got.body, w.health.Load())
	}
	if n := rig.countLog("proxy hold started"); n != 0 || policy.Active() != 0 {
		t.Fatalf("%d turns were held for a peer nothing here can start; logs:\n%s", n, rig.logs.String())
	}
}

// After two failed checks the breaker is open too, and a turn that skips the
// peer for its breaker is not held for it either.
func TestATurnIsNotHeldForAPeerDownAtItsCheckWhoseBreakerIsOpen(t *testing.T) {
	w := stoppedPeer(t)
	rig, policy := wakeRig(t, w, 20*time.Second)
	timedTurn(rig, "first")
	rig.settle(t, 1)
	forgetFailedCheck(w.pool)
	timedTurn(rig, "second")
	rig.settle(t, 1)
	if w.pool.breaker.allow(time.Now()) {
		t.Fatalf("two failed checks left the breaker closed; logs:\n%s", rig.logs.String())
	}
	got, took := timedTurn(rig, "third")
	rig.settle(t, 1)
	if got.status != http.StatusServiceUnavailable || took > time.Second || rig.countLog("proxy hold started") != 0 || policy.Active() != 0 {
		t.Fatalf("with the breaker open the turn got %d after %s; want the 503 at once and no hold; logs:\n%s", got.status, took, rig.logs.String())
	}
}

// A pin to an account the found-down peer last listed is not held for it.
func TestAPinIsNotHeldForAPeerDownAtItsCheck(t *testing.T) {
	w := stoppedPeer(t)
	w.pool.admin.store(remotePoolUsagePath, []byte(`[{"id":"acct-a","provider":"claude"}]`), nil)
	rig, policy := wakeRig(t, w, 20*time.Second)
	for _, session := range []string{"first", "second"} {
		started := time.Now()
		resp, body, err := rig.turn(t, context.Background(), pinned("acct-a"))
		if err != nil {
			t.Fatal(err)
		}
		rig.settle(t, 1)
		took := time.Since(started)
		if resp.StatusCode != http.StatusServiceUnavailable || took > silentEdgeHeaderTimeout/2 || !strings.Contains(body, `requested account "acct-a" not found`) {
			t.Fatalf("%s pinned turn got %d %q after %s; want the not-found 503 at once; logs:\n%s", session, resp.StatusCode, body, took, rig.logs.String())
		}
	}
	if checks, posts := edgeLines(w); rig.countLog("proxy hold started") != 0 || policy.Active() != 0 || checks != 1 || posts != 0 {
		t.Fatalf("held %d, edge %q; want no hold and one check; logs:\n%s", rig.countLog("proxy hold started"), w.silentLines(), rig.logs.String())
	}
}

// A check whose request never left finds nothing down: a refused or failed
// dial can be this machine's network, so the turn is held, as for a laptop
// that dropped off its network (§58), and the breaker judges it as before.
func TestACheckThatNeverLeftFindsNothingDown(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail error
	}{
		{"a refused dial", refusedFailure()},
		{"no route", &net.OpError{Op: "dial", Net: "tcp4", Err: &net.OpError{Op: "connect", Err: syscall.ENETUNREACH}}},
		{"a failed lookup", dnsFailure("box.example")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWakeBox(t, refusing)
			transport := w.pool.client.Transport.(*http.Transport)
			transport.DialContext = func(context.Context, string, string) (net.Conn, error) { return nil, tc.fail }
			rig, policy := wakeRig(t, w, 1500*time.Millisecond)
			done := make(chan heldTurn, 1)
			go func() { done <- wakeTurn(rig, "offline") }()
			waitFor(t, "the turn to be held", func() bool { return policy.Active() == 1 })
			got := <-done
			rig.settle(t, 1)
			if got.status != http.StatusBadGateway || w.pool.downAtCheck() || strings.Contains(rig.logs.String(), "skipped_for") {
				t.Fatalf("got %d, down at its check %v; want the hold's 502 and the peer not down at its check; logs:\n%s", got.status, w.pool.downAtCheck(), rig.logs.String())
			}
		})
	}
}

// A peer that answers is checked once when it has been
// quiet, not while it is busy, and nothing runs.
func TestAQuietPeerIsCheckedOnceAndServes(t *testing.T) {
	w := newWakeBox(t, refusing)
	if err := os.WriteFile(w.flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rig, _ := wakeRig(t, w, 5*time.Second)
	for _, session := range []string{"first", "second"} {
		if got := wakeTurn(rig, session); got.status != http.StatusOK || !strings.Contains(got.body, "msg_box") {
			t.Fatalf("%s turn got %d %q", session, got.status, got.body)
		}
		rig.settle(t, 1)
	}
	if w.health.Load() != 1 {
		t.Fatalf("the peer answered %d checks for two turns in a row, want one; logs:\n%s", w.health.Load(), rig.logs.String())
	}
}

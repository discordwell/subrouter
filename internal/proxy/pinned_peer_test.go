package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
)

// PATCHES §124: a client's pin to an account this daemon does not have is
// served by the peer that holds it.

// pinPeer is a real peer daemon holding one account, in front of an upstream
// that answers each turn naming the account it was sent on. front records
// what reached the daemon.
type pinPeer struct {
	rig      *holdRig
	upstream atomic.Int64
	mu       sync.Mutex
	seen     []http.Header
	front    *httptest.Server
}

func newPinPeer(t *testing.T, account string) *pinPeer {
	t.Helper()
	p := &pinPeer{}
	// The rig counts each handler run on a buffered channel nobody reads for
	// a peer; drained until after the rig closes, so a peer asked many times
	// fails its test rather than blocking in Close.
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	p.rig = newHoldRig(t, holdRigOptions{
		upstream: func(w http.ResponseWriter, r *http.Request) {
			p.upstream.Add(1)
			_, _ = io.WriteString(w, `{"id":"msg_`+strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-")+`"}`)
		},
		accounts: []accounts.Account{{ID: account, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-" + account}},
	})
	go func() {
		for {
			select {
			case <-p.rig.handled:
			case <-done:
				return
			}
		}
	}()
	p.front = httptest.NewServer(p.recording(p.proxy(t)))
	t.Cleanup(p.front.Close)
	return p
}

func (p *pinPeer) proxy(t *testing.T) http.Handler {
	target, err := url.Parse(p.rig.daemon.URL)
	if err != nil {
		t.Fatal(err)
	}
	return httputil.NewSingleHostReverseProxy(target)
}

// recording notes every turn that reaches the peer; usage reads and health
// checks are not turns.
func (p *pinPeer) recording(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/_subrouter/") {
			p.mu.Lock()
			p.seen = append(p.seen, r.Header.Clone())
			p.mu.Unlock()
		}
		next.ServeHTTP(w, r)
	})
}

func (p *pinPeer) turns() []http.Header {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]http.Header(nil), p.seen...)
}

func (p *pinPeer) pool(name string) *RemotePool {
	return boxOf(config.Box{Name: name, Address: p.front.URL, Token: config.Secret(holdTestProxyToken)})
}

// fakePeer answers every turn with one canned answer, as a daemon of another
// build would. Like any daemon, it answers its health check.
func fakePeer(t *testing.T, status int, reason, body string, count *atomic.Int64) *RemotePool {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answeredHealth(w, r) {
			return
		}
		if r.URL.Path == remotePoolUsagePath {
			http.Error(w, "admin token required", http.StatusUnauthorized)
			return
		}
		count.Add(1)
		if reason != "" {
			w.Header().Set(subrouterReasonHeader, reason)
		}
		http.Error(w, body, status)
	}))
	t.Cleanup(srv.Close)
	return boxOf(config.Box{Name: "fake", Address: srv.URL})
}

func localAnswering(served *atomic.Int64) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		_, _ = io.WriteString(w, `{"id":"msg_local_`+strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-")+`"}`)
	}
}

func pinned(account string, more ...string) http.Header {
	header := http.Header{"X-Subrouter-Account": {account}}
	for i := 0; i+1 < len(more); i += 2 {
		header.Set(more[i], more[i+1])
	}
	return header
}

func TestAPinToAnAccountOnAPeerIsServedThere(t *testing.T) {
	peerA, peerB := newPinPeer(t, "acct-a"), newPinPeer(t, "acct-b")
	var local atomic.Int64
	rig := newHoldRig(t, holdRigOptions{hold: waitsFor(10 * time.Second), upstream: localAnswering(&local),
		accounts: []accounts.Account{{ID: "local-1", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-local-1"}},
		peers:    []*RemotePool{peerA.pool("a"), peerB.pool("b")}})

	resp, body, err := rig.turn(t, context.Background(), pinned("acct-b"))
	if err != nil {
		t.Fatal(err)
	}
	rig.settle(t, 1)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "msg_acct-b") {
		t.Fatalf("a pin to acct-b on peer b got %d %q; logs:\n%s", resp.StatusCode, body, rig.logs.String())
	}
	if got := resp.Header.Get(subrouterPeerHeader); got != "b" {
		t.Fatalf("X-Subrouter-Peer = %q, want b", got)
	}
	if len(peerA.turns()) != 1 || peerA.upstream.Load() != 0 {
		t.Fatalf("peer a saw %d turns and served %d; want it asked once and serving none", len(peerA.turns()), peerA.upstream.Load())
	}
	turns := peerB.turns()
	if len(turns) != 1 || peerB.upstream.Load() != 1 {
		t.Fatalf("peer b saw %d turns and served %d, want 1 and 1", len(turns), peerB.upstream.Load())
	}
	if got := turns[0].Get("X-Subrouter-Account"); got != "acct-b" {
		t.Fatalf("peer b got the pin %q, want acct-b", got)
	}
	if got := turns[0].Get(remotePoolTargetAccountHeader); got != "" {
		t.Fatalf("a pinned forward carried the target %q; a pin is not a target", got)
	}
	if local.Load() != 0 {
		t.Fatal("a pin to a peer's account reached this daemon's upstream")
	}

	// A pin to a local account is served here and asks no peer.
	resp, body, err = rig.turn(t, context.Background(), pinned("local-1"))
	if err != nil {
		t.Fatal(err)
	}
	rig.settle(t, 1)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "msg_local_local-1") || len(peerA.turns())+len(peerB.turns()) != 2 {
		t.Fatalf("a pin to local-1 got %d %q, peers asked %d times in all, want served here and no peer asked", resp.StatusCode, body, len(peerA.turns())+len(peerB.turns()))
	}

	// A pin no peer holds: each is asked once, and the 503 says so.
	resp, body, err = rig.turn(t, context.Background(), pinned("nobody"))
	if err != nil {
		t.Fatal(err)
	}
	rig.settle(t, 1)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, `requested account "nobody" not found here or on any peer`) ||
		resp.Header.Get(subrouterReasonHeader) != pinNotHeldReason {
		t.Fatalf("a pin nobody holds got %d %q (reason %q)", resp.StatusCode, body, resp.Header.Get(subrouterReasonHeader))
	}
	if len(peerA.turns()) != 2 || len(peerB.turns()) != 2 || rig.countLog("proxy hold started") != 0 {
		t.Fatalf("a pin nobody holds asked a %d and b %d times in all and held %d times; want one more each and no hold",
			len(peerA.turns()), len(peerB.turns()), rig.countLog("proxy hold started"))
	}
}

// A peer that refuses the pinned account for any other reason than that it does not hold it
// has answered: the next peer is not asked, and the turn is not held.
func TestAPinTakesAnyOtherAnswerAsTheAnswer(t *testing.T) {
	t.Run("any other refusal", func(t *testing.T) {
		var asked atomic.Int64
		refusing := fakePeer(t, http.StatusServiceUnavailable, "account_selection", `requested account "acct-b" answers only the control plane`, &asked)
		peerB := newPinPeer(t, "acct-b")
		rig := newHoldRig(t, holdRigOptions{hold: waitsFor(10 * time.Second), upstream: noLocalUpstream(t), exhausted: true,
			peers: []*RemotePool{refusing, peerB.pool("b")}})
		resp, body, err := rig.turn(t, context.Background(), pinned("acct-b"))
		if err != nil {
			t.Fatal(err)
		}
		rig.settle(t, 1)
		if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "answers only the control plane") {
			t.Fatalf("got %d %q; want the refusing peer's own answer", resp.StatusCode, body)
		}
		if asked.Load() != 1 || len(peerB.turns()) != 0 || rig.countLog("proxy hold started") != 0 {
			t.Fatalf("refusing peer asked %d times, b %d, holds %d; want once, never, none", asked.Load(), len(peerB.turns()), rig.countLog("proxy hold started"))
		}
	})
}

// A pin that may not travel keeps today's answer: no peer is asked.
func TestAPinThatMayNotTravelIsNotForwarded(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header http.Header
	}{
		{"X-Subrouter-No-Retry", pinned("acct-b", "X-Subrouter-No-Retry", "1")},
		{"forwarded by another daemon", pinned("acct-b", remotePoolHopHeader, "1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peerB := newPinPeer(t, "acct-b")
			rig := newHoldRig(t, holdRigOptions{hold: waitsFor(10 * time.Second), upstream: noLocalUpstream(t), exhausted: true,
				peers: []*RemotePool{peerB.pool("b")}})
			resp, body, err := rig.turn(t, context.Background(), tc.header)
			if err != nil {
				t.Fatal(err)
			}
			rig.settle(t, 1)
			if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, `requested account "acct-b" not found`) ||
				strings.Contains(body, "any peer") || len(peerB.turns()) != 0 {
				t.Fatalf("got %d %q with the peer asked %d times; want today's 503 and no peer asked", resp.StatusCode, body, len(peerB.turns()))
			}
		})
	}
}

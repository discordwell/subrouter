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

func pinned(account string, more ...string) http.Header {
	header := http.Header{"X-Subrouter-Account": {account}}
	for i := 0; i+1 < len(more); i += 2 {
		header.Set(more[i], more[i+1])
	}
	return header
}

// Which box serves a pin is the front's to find out (relay.TestAPinIsServedWhereItsAccountIs).
// The box is sent the client's pin and no choice of this daemon, and when nobody has the
// account the 503 says so. A pin that asks for one try goes nowhere else.
func TestAPinThatNobodyHereHas(t *testing.T) {
	peerA, peerB := newPinPeer(t, "acct-a"), newPinPeer(t, "acct-b")
	rig := newHoldRig(t, holdRigOptions{hold: waitsFor(10 * time.Second), upstream: noLocalUpstream(t), exhausted: true,
		peers: []*RemotePool{peerA.pool("a"), peerB.pool("b")}})
	for _, c := range []struct {
		pin    http.Header
		status int
		says   string
		asked  int // how many turns the two boxes have been sent by then
	}{
		{pinned("acct-b", "X-Subrouter-No-Retry", "1"), http.StatusServiceUnavailable, `requested account "acct-b" not found`, 0},
		{pinned("acct-b"), http.StatusOK, "msg_acct-b", 2},
		{pinned("nobody"), http.StatusServiceUnavailable, `requested account "nobody" not found here or on any peer`, 4},
	} {
		resp, body, err := rig.turn(t, context.Background(), c.pin)
		if err != nil {
			t.Fatal(err)
		}
		rig.settle(t, 1)
		if asked := len(peerA.turns()) + len(peerB.turns()); resp.StatusCode != c.status || !strings.Contains(body, c.says) || asked != c.asked {
			t.Errorf("%v: got %d %q after %d turns to the boxes, want %d with %q after %d", c.pin, resp.StatusCode, body, asked, c.status, c.says, c.asked)
		}
	}
	if got := peerB.turns()[0]; got.Get("X-Subrouter-Account") != "acct-b" || got.Get(remotePoolTargetAccountHeader) != "" {
		t.Errorf("the box got the pin %q and the target %q", got.Get("X-Subrouter-Account"), got.Get(remotePoolTargetAccountHeader))
	}
}

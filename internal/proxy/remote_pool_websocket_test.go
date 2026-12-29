package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// dialThroughSubrouter wraps a Server's handler in an httptest server and opens
// a websocket through it, the way a Codex client would.
func dialThroughSubrouter(t *testing.T, s Server, path string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	return dialThroughSubrouterWithHeader(t, s, path, nil)
}

// dialThroughSubrouterWithHeader is dialThroughSubrouter carrying the client's
// own headers (agent, window id), so the handler keys the socket to a session.
func dialThroughSubrouterWithHeader(t *testing.T, s Server, path string, header http.Header) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	front := httptest.NewServer(s.Handler())
	t.Cleanup(front.Close)
	return websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(front.URL, "http")+path, header)
}

// Websocket turns set and keep the peer hold (PATCHES §21). Codex opens every
// model turn as a websocket, and the forward never set a hold: the next turn
// re-ran local selection and a peer-served conversation could snap back to a
// local account mid-thread. A dial error also cleared the hold before looking
// at why, so one blip or a client cancel ended a warm session the HTTP path
// (§20) keeps.

// A peer's websocket 101 names the account that took it, as its HTTP responses
// do, so the forwarding side's hold can say where the session lives.
func TestALocalWebSocketUpgradeNamesItsAccount(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		_ = conn.Close()
	}))
	t.Cleanup(upstream.Close)
	server := Server{
		Upstream: mustURL(t, upstream.URL),
		Accounts: []accounts.Account{{
			ID: "a@example.com", AuthMode: accounts.AuthModeOAuth, Token: "selected-token", AccountID: "acct-1",
		}},
		Sessions:     newSessionStore(t),
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1024,
	}

	conn, response, err := dialThroughSubrouterWithHeader(t, server, "/v1/responses",
		http.Header{"X-Codex-Window-Id": []string{"window-1"}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if got := response.Header.Get(subrouterAccountHeader); got != "a@example.com" {
		t.Fatalf("101 %s = %q, want the account that took the upgrade", subrouterAccountHeader, got)
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

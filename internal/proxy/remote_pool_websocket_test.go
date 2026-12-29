package proxy

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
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

// A chat that is pinned to an account of a box may go nowhere else, so its client hears of the limit there. The
// laptop closed the socket for a new start each time, since an account of its own had room (found by the
// review of 2026-12-29).
func TestAPinnedChatHearsOfTheLimitOfItsAccountOnABox(t *testing.T) {
	const limit = `{"type":"error","error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`
	provider := onSockets(func(string) []string { return []string{limit} })
	box := newPooled(t, provider, []accounts.Account{codexLogin("theirs")}, scored("theirs", 0.8))
	laptop := newProxyTestServer(t, Server{
		CodexUpstream: mustURL(t, "http://127.0.0.1:1"), Accounts: []accounts.Account{codexLogin("mine")}, Sessions: newSessionStore(t),
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{scored("mine", 0.8)})),
		PeerSet:      boxes(boxOf(config.Box{Address: box.url})), MaxBodyBytes: 1 << 20,
	}.Handler())
	for _, header := range []string{"X-Subrouter-Account-ID", "X-Subrouter-Account"} {
		client := &pooled{t: t, url: laptop.URL}
		conn := client.socket("/v1/responses", "X-Subrouter-Session", "pinned", header, "theirs")
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-5.6-sol"}`))
		if _, body, err := conn.ReadMessage(); string(body) != limit {
			t.Errorf("%s: the client got %q, %v, want the limit", header, body, err)
		}
	}
}

// A chat whose account on a box is spent goes on at the laptop's own account, whatever the box makes of it. One
// of an older build kept the chat, and its socket closed for a new start each time (found by the review of
// 2026-12-29).
func TestAChatLeavesTheSpentAccountOfAnOlderBox(t *testing.T) {
	spent := onSockets(func(string) []string {
		return []string{`{"type":"error","error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`}
	})
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == offerPath {
			writeJSON(w, offerAnswer{Offers: []accountOffer{}, whoseAnswer: whoseAnswer{Session: "chat", Account: "theirs"}})
			return
		}
		asDaemon(spent).ServeHTTP(w, r)
	}))
	defer box.Close()
	const done = `{"type":"response.completed","response":{"id":"r"}}`
	provider := httptest.NewServer(onSockets(func(string) []string { return []string{done} }))
	defer provider.Close()
	client := &pooled{t: t, url: newProxyTestServer(t, Server{
		CodexUpstream: mustURL(t, provider.URL), Accounts: []accounts.Account{codexLogin("mine")}, Sessions: newSessionStore(t),
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{scored("mine", 0.8)})),
		PeerSet:      boxes(boxOf(config.Box{Address: box.URL})), MaxBodyBytes: 1 << 20,
	}.Handler()).URL}
	var got []string
	for range 2 {
		conn := client.socket("/v1/responses", "X-Subrouter-Session", "chat")
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-5.6-sol"}`))
		_, body, err := conn.ReadMessage()
		if websocket.IsCloseError(err, websocket.CloseTryAgainLater) {
			body = []byte("1013")
		}
		got = append(got, string(body))
	}
	if want := []string{"1013", done}; !slices.Equal(got, want) {
		t.Errorf("the client got %q, want %q", got, want)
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

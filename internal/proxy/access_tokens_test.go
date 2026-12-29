package proxy

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/tenant"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/gorilla/websocket"
)

// Named access tokens (PATCHES §43): what the log says of them, and what a
// client learns of the pool. What each opens stands in testdata/callers.txt.

type namedTokenFixture struct {
	store      accesstoken.Store
	membership string // "alice"
	admin      string // "laptop"
	peer       string // "laptop-peer" (PATCHES §43.1)
}

func newNamedTokenFixture(t *testing.T) (namedTokenFixture, *accesstoken.Checker) {
	t.Helper()
	fixture := namedTokenFixture{store: accesstoken.Store{Path: accesstoken.PathIn(t.TempDir())}}
	for _, token := range []struct {
		name   string
		role   accesstoken.Role
		secret *string
	}{{"alice", accesstoken.RoleMembership, &fixture.membership}, {"laptop", accesstoken.RoleAdmin, &fixture.admin}, {"laptop-peer", accesstoken.RolePeer, &fixture.peer}} {
		secret, _, err := fixture.store.Mint(token.name, token.role, time.Now().Add(24*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		*token.secret = secret
	}
	return fixture, accesstoken.NewChecker(fixture.store.Path, nil)
}

// namedTokenServer is the box's configuration: both static tokens set, as
// serve requires for --public-addr, plus named tokens.
func namedTokenServer(t *testing.T) (Server, namedTokenFixture) {
	t.Helper()
	fixture, checker := newNamedTokenFixture(t)
	return Server{Sessions: newSessionStore(t), AdminToken: "admin-token", LocalProxyToken: "proxy-token", AccessTokens: checker}, fixture
}

// membershipPoolServer is namedTokenServer with two Codex accounts, whose IDs are email addresses, before upstream.
func membershipPoolServer(t *testing.T, upstream *url.URL) (Server, namedTokenFixture) {
	t.Helper()
	server, fixture := namedTokenServer(t)
	server.Upstream, server.Scheduler, server.MaxBodyBytes = upstream, selectacct.NewScheduler(nil), 1024
	server.Accounts = []accounts.Account{
		{ID: "pooled-owner@example.com", AuthMode: accounts.AuthModeOAuth, Token: "owner-token"},
		{ID: "pooled-second@example.com", AuthMode: accounts.AuthModeOAuth, Token: "second-token"},
	}
	return server, fixture
}

func serveCode(handler http.Handler, method, path, remote string, headers map[string]string) int {
	req := httptest.NewRequest(method, path, nil)
	req.RemoteAddr = remote
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec.Code
}

func bearer(token string) map[string]string {
	if token == "" {
		return nil
	}
	return map[string]string{"Authorization": "Bearer " + token}
}

// onSocketOrNot answers a turn, by HTTP or on a socket, and says that an account of its own served it.
func onSocketOrNot(account string) http.Handler {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stamp := http.Header{}
		if account != "" {
			stamp.Set(subrouterAccountHeader, account)
		}
		if !websocket.IsWebSocketUpgrade(r) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(subrouterAccountHeader, account)
			_, _ = io.WriteString(w, `{"ok":true}`)
			return
		}
		conn, err := upgrader.Upgrade(w, r, stamp)
		if err != nil {
			return
		}
		defer conn.Close()
		for err == nil {
			_, _, err = conn.ReadMessage()
		}
	})
}

// comeIn sends a turn to a daemon, by HTTP or on a socket, and gives back what the answer begins with.
func comeIn(t *testing.T, daemon string, socket bool, headers map[string]string) (int, http.Header) {
	t.Helper()
	header := http.Header{}
	for name, value := range headers {
		header.Set(name, value)
	}
	if socket {
		conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(daemon, "http")+"/v1/responses", header)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.Close()
		return response.StatusCode, response.Header
	}
	request, err := http.NewRequest(http.MethodPost, daemon+"/v1/responses", strings.NewReader(`{"model":"gpt-5"}`))
	if err != nil {
		t.Fatal(err)
	}
	header.Set("Content-Type", "application/json")
	request.Header = header
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	return response.StatusCode, response.Header
}

// The log says by name who paid for a turn, who gave a command, by whichever of four gates, and who was refused, once and also after their
// token has ended. It says of nobody that they were refused who was served, and it has no token in it.
func TestTheLogNamesWhoCame(t *testing.T) {
	const near, far = "100.64.0.9:5555", "203.0.113.9:5555"
	server, tokens := membershipPoolServer(t, mustParseURL(t, "https://provider.test"))
	ended, _, err := tokens.store.Mint("gone", accesstoken.RoleAdmin, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tokens.store.Revoke("gone"); err != nil {
		t.Fatal(err)
	}
	server.Transport = proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
	})
	server.PublicAdmin = true
	for _, row := range []struct {
		name, method, path, from, token string
		public                          bool
		want, not                       string
	}{
		{name: "a client's turn", method: "POST", path: "/v1/responses", from: near, token: tokens.membership, want: "caller=alice"},
		{name: "a turn on the shared token", method: "POST", path: "/v1/responses", from: near, token: "proxy-token", want: "caller=" + callerStaticProxy},
		{name: "a command", method: "GET", path: "/_subrouter/sessions", from: near, token: tokens.admin, want: "caller=laptop method=GET path=/_subrouter/sessions "},
		{name: "a new tenant", method: "POST", path: "/_subrouter/tenants", from: near, token: tokens.admin, want: "caller=laptop method=POST path=/_subrouter/tenants "},
		{name: "a lease", method: "POST", path: "/internal/v1/session-leases", from: near, token: tokens.admin, want: "caller=laptop method=POST path=/internal/v1/session-leases "},
		{name: "a login", method: "POST", path: "/_subrouter/account-import", from: near, token: tokens.admin, want: "caller=laptop method=POST path=/_subrouter/account-import "},
		{name: "a command at the public address", method: "GET", path: "/_subrouter/drain-status", from: far, token: tokens.admin, public: true, want: "listener=public"},
		{name: "a turn with a token that has ended", method: "POST", path: "/v1/responses", from: near, token: ended, want: `caller=gone role=admin reason=revoked`},
		{name: "a turn with an administrator's token at the public address", method: "POST", path: "/v1/messages", from: far, token: tokens.admin, public: true, want: "caller=laptop role=admin reason=admin_token"},
		{name: "a command on this machine, where nobody needs one", method: "GET", path: "/_subrouter/sessions", from: "127.0.0.1:5555", token: ended, not: "refused"},
	} {
		var log syncBuffer
		server.Logger = slog.New(slog.NewTextHandler(&log, nil))
		handler := (&MultiTenant{Base: server, Registry: tenant.NewRegistry(t.TempDir())}).Handler(server.Handler())
		if row.public {
			handler = server.PublicHandler()
		}
		r := httptest.NewRequest(row.method, "http://127.0.0.1:31415"+row.path, strings.NewReader(`{"model":"gpt-5","name":"friend"}`))
		r.RemoteAddr = row.from
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+row.token)
		answer := httptest.NewRecorder()
		handler.ServeHTTP(answer, r)
		if text := log.String(); !strings.Contains(text, row.want) || strings.Count(text, "refused") > 1 || row.not != "" && (strings.Contains(text, row.not) || answer.Code != http.StatusOK) {
			t.Errorf("%s: answered with %d, and the log says\n%swant %q and not %q", row.name, answer.Code, text, row.want, row.not)
		} else if strings.Contains(text, strings.TrimPrefix(row.token, accesstoken.Prefix)) {
			t.Errorf("%s: the token is in the log", row.name)
		}
	}
	// Each turn of Codex is on a socket.
	var log syncBuffer
	provider := httptest.NewServer(onSocketOrNot(""))
	defer provider.Close()
	server.Logger, server.Upstream = slog.New(slog.NewTextHandler(&log, nil)), mustParseURL(t, provider.URL)
	daemon := httptest.NewServer(server.Handler())
	defer daemon.Close()
	comeIn(t, daemon.URL, true, bearer(tokens.membership))
	if text := log.String(); !strings.Contains(text, "transport=websocket") || !strings.Contains(text, "caller=alice") {
		t.Errorf("the log of a socket says\n%s", text)
	}
}

// Whoever shares a pool as a client spends it and never learns which accounts are in it, which are email addresses: not by the answer of
// this daemon, nor by that of a box behind it, nor by asking for an account by name. The shared token sees and steers as the link
// between two boxes needs it.
func TestAClientLearnsNoAccount(t *testing.T) {
	provider, box := httptest.NewServer(onSocketOrNot("")), httptest.NewServer(asDaemon(onSocketOrNot("pooled-on-the-box@example.com")))
	defer provider.Close()
	defer box.Close()
	server, tokens := membershipPoolServer(t, mustParseURL(t, provider.URL))
	before := server
	before.Accounts, before.PeerSet, before.Sessions = nil, boxes(boxOf(config.Box{Address: box.URL, Token: "peer-token"})), newSessionStore(t)
	(&frontWait{}).on(&before)
	for where, server := range map[string]Server{"here": server, "by a box": before} {
		daemon := httptest.NewServer(server.Handler())
		defer daemon.Close()
		for _, socket := range []bool{false, true} {
			shared := bearer("proxy-token")
			shared["X-Subrouter-Session"] = "shared"
			if code, answer := comeIn(t, daemon.URL, socket, shared); code/100 > 2 || !strings.HasPrefix(answer.Get(subrouterAccountHeader), "pooled-") {
				t.Fatalf("%s, on a socket %v: the shared token gets %d and hears of %q", where, socket, code, answer.Get(subrouterAccountHeader))
			}
			for _, selector := range []string{"X-Nothing", remotePoolTargetAccountHeader, "X-Subrouter-Account-ID", "X-Subrouter-Account", "X-Subrouter-Preferred-Account-ID"} {
				client := bearer(tokens.membership)
				client["X-Subrouter-Session"], client[selector] = "of-"+selector, "guess@example.com"
				code, answer := comeIn(t, daemon.URL, socket, client)
				for _, tells := range []string{subrouterAccountHeader, subrouterPeerHeader, remotePoolTargetRefusedHeader} {
					if answer.Get(tells) != "" || code/100 > 2 {
						t.Errorf("%s, on a socket %v, with %s: a client gets %d and hears %s: %s", where, socket, selector, code, tells, answer.Get(tells))
					}
				}
			}
		}
	}
	public := httptest.NewServer(server.PublicHandler())
	defer public.Close()
	probe := bearer("proxy-token")
	probe[remotePoolTargetAccountHeader] = "guess@example.com"
	if code, _ := comeIn(t, public.URL, false, probe); code != http.StatusConflict {
		t.Errorf("the shared token asks for an account that is not here = %d, want 409", code)
	}
}

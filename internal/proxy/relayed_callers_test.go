package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/tenant"
	"github.com/discordwell/subrouter/selectacct"
)

// The README has tenants come by https://host/t/KEY, through a web server on the machine that speaks TLS. Whoever comes by that
// shows a key or a token, also where the web server names nobody (found 2026-12-28). A program on the machine itself then needs the
// machine's token, and is told how to get it.
func TestNobodyIsHereBehindARelay(t *testing.T) {
	for _, row := range []struct {
		name                         string
		tenants, relayed, says       bool // the relay names its caller, as Caddy does and nginx does not by itself
		method, path, token, key     string
		want                         int
		body                         string
		overClaudeSocket, controlled bool
	}{
		{name: "a stranger's turn", tenants: true, relayed: true, path: "/v1/responses", want: http.StatusForbidden},
		{name: "a stranger's turn, by a relay that names them", tenants: true, relayed: true, says: true, path: "/v1/responses", want: http.StatusForbidden},
		{name: "a stranger's command", tenants: true, relayed: true, path: "/_subrouter/tenants", want: http.StatusUnauthorized},
		{name: "a stranger's lease", tenants: true, relayed: true, path: "/internal/v1/session-leases", want: http.StatusUnauthorized},
		{name: "a stranger's turn, where nobody else uses the machine", relayed: true, says: true, path: "/v1/responses", want: http.StatusForbidden},
		{name: "a stranger's command there", relayed: true, says: true, path: "/_subrouter/drain", want: http.StatusUnauthorized},
		{name: "a tenant", tenants: true, relayed: true, path: "/t/KEY/v1/responses", want: http.StatusOK, body: "Bearer sk-tenant"},
		{name: "the token of a box, which has ended", tenants: true, relayed: true, says: true, path: "/v1/responses", token: "srk_ended", want: http.StatusUnauthorized},
		{name: "a program here with the machine's token", tenants: true, path: "/v1/responses", token: "the-machines-token", want: http.StatusOK, body: "Bearer operators-login"},
		// Claude Code takes a 401 for the end of its own login, and another machine's front goes on to the next box for nothing else.
		{name: "a program here without it", tenants: true, path: "/v1/responses", token: "a login of its own", want: http.StatusForbidden, body: "sr config set token"},
		{name: "a turn over Claude's socket", tenants: true, path: "/v1/responses", overClaudeSocket: true, want: http.StatusOK, body: "Bearer operators-login"},
		{name: "a tenant, made over control.sock", tenants: true, path: "/_subrouter/tenants", controlled: true, want: http.StatusOK, body: "srt_"},
		{name: "a program where nobody else uses the machine", path: "/v1/responses", want: http.StatusOK, body: "Bearer operators-login"},
	} {
		t.Run(row.name, func(t *testing.T) {
			base := Server{
				Sessions: newSessionStore(t), Scheduler: selectacct.NewScheduler(nil), MaxBodyBytes: 1024, Upstream: mustParseURL(t, "https://provider.test"),
				Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(r.Header.Get("Authorization"))), Request: r}, nil
				}),
				Accounts:      []accounts.Account{{ID: "operator@example.com", AuthMode: accounts.AuthModeOAuth, Token: "operators-login"}},
				MachineTokens: func() (bool, []string) { return false, []string{"the-machines-token"} },
			}
			multi := &MultiTenant{Base: base, Registry: tenant.NewRegistry(t.TempDir())}
			if row.tenants {
				created, key, err := multi.Registry.Create("alpha")
				if err != nil {
					t.Fatal(err)
				}
				writeTenantAPIKeyAccount(t, multi.Registry, created.ID, "apikey:a", "sk-tenant")
				row.path = strings.Replace(row.path, "KEY", key, 1)
			}
			handler := multi.Handler(base.Handler())
			r, w := requestFromHere(http.MethodPost, row.path, strings.NewReader(`{"name":"beta"}`)), httptest.NewRecorder()
			r.Header.Set("Content-Type", "application/json")
			if row.token != "" {
				r.Header.Set("Authorization", "Bearer "+row.token)
			}
			switch {
			case row.relayed:
				daemon := httptest.NewServer(handler)
				defer daemon.Close()
				r.RemoteAddr, r.Host = "198.51.100.7:5555", "sr.example.com"
				(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
					r.SetURL(mustParseURL(t, daemon.URL))
					if r.Out.Host = r.Out.URL.Host; row.says {
						r.Out.Host = r.In.Host
						r.SetXForwarded()
					}
				}}).ServeHTTP(w, r)
			case row.overClaudeSocket:
				r.Host = "api.anthropic.com"
				handler.ServeHTTP(w, r.WithContext(ClaudeSocketConnContext(r.Context())))
			case row.controlled:
				r.RemoteAddr = "control.sock uid=0 pid=7"
				multi.ControlHandler().ServeHTTP(w, r)
			default:
				handler.ServeHTTP(w, r)
			}
			if w.Code != row.want || !strings.Contains(w.Body.String(), row.body) {
				t.Errorf("%d %q, want %d and %q", w.Code, w.Body, row.want, row.body)
			}
		})
	}
	// Who somebody is on the tailnet is not known where a relay on another machine there speaks for them.
	tailnet := Server{Sessions: newSessionStore(t), TailnetAuth: &stubTailnetAuth{allow: true}, MaxBodyBytes: 1024}.Handler()
	for forwarded, want := range map[string]int{"": http.StatusOK, "198.51.100.7": http.StatusUnauthorized} {
		if got := serveCode(tailnet, http.MethodGet, "http://100.64.0.1:31415/_subrouter/sessions", "100.64.0.9:5555", map[string]string{"X-Forwarded-For": forwarded}); got != want {
			t.Errorf("a machine of the tailnet that speaks for %q gets %d, want %d", forwarded, got, want)
		}
	}
}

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
// shows a key or a token (found 2026-12-28).
func TestNobodyIsHereBehindARelay(t *testing.T) {
	const machineToken = "the-machines-token"
	daemon := func(t *testing.T, tenants bool) (url string, multi *MultiTenant, key string) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, r.Header.Get("Authorization"))
		}))
		t.Cleanup(upstream.Close)
		base := Server{
			Upstream: mustParseURL(t, upstream.URL), Sessions: newSessionStore(t), Scheduler: selectacct.NewScheduler(nil), MaxBodyBytes: 1024,
			Accounts:      []accounts.Account{{ID: "operator@example.com", AuthMode: accounts.AuthModeOAuth, Token: "operators-login"}},
			MachineTokens: func() (bool, []string) { return false, []string{machineToken} },
		}
		multi = &MultiTenant{Base: base, Registry: tenant.NewRegistry(t.TempDir())}
		if tenants {
			created, made, err := multi.Registry.Create("alpha")
			if err != nil {
				t.Fatal(err)
			}
			writeTenantAPIKeyAccount(t, multi.Registry, created.ID, "apikey:a", "sk-tenant")
			key = made
		}
		server := httptest.NewServer(multi.Handler(base.Handler()))
		t.Cleanup(server.Close)
		return server.URL, multi, key
	}
	// A relay as nginx is without a line about headers, and one as Caddy is.
	relay := func(t *testing.T, to string, says bool) string {
		target := mustParseURL(t, to)
		server := httptest.NewServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			if says {
				r.Out.Host = "sr.example.com"
				r.Out.Header.Set("X-Forwarded-For", "198.51.100.7")
			}
		}})
		t.Cleanup(server.Close)
		return server.URL
	}
	ask := func(t *testing.T, method, url, body, token string) (int, string) {
		t.Helper()
		request, err := http.NewRequest(method, url, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		answer, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, string(answer)
	}
	closed := []struct{ method, path, body string }{
		{http.MethodPost, "/v1/responses", `{}`},
		{http.MethodGet, "/_subrouter/sessions", ""},
		{http.MethodPost, "/_subrouter/drain", ""},
		{http.MethodPost, "/_subrouter/reload-accounts", ""},
		{http.MethodPost, "/_subrouter/tenants", `{"name":"stranger"}`},
		{http.MethodPost, "/internal/v1/session-leases", `{}`},
	}
	for _, c := range []struct {
		name          string
		tenants, says bool
	}{{"tenants, and a relay that says nothing", true, false}, {"tenants, and a relay that names its caller", true, true}, {"no tenants, and a relay that names its caller", false, true}} {
		t.Run(c.name, func(t *testing.T) {
			direct, _, key := daemon(t, c.tenants)
			url := relay(t, direct, c.says)
			for _, asked := range closed {
				if code, body := ask(t, asked.method, url+asked.path, asked.body, ""); code != http.StatusUnauthorized && code != http.StatusForbidden {
					t.Errorf("%s %s with no key answers %d %q", asked.method, asked.path, code, body)
				}
			}
			if code, body := ask(t, http.MethodPost, url+"/t/"+key+"/v1/responses", `{}`, ""); c.tenants && body != "Bearer sk-tenant" {
				t.Errorf("the tenant's own turn answers %d %q", code, body)
			}
		})
	}
	t.Run("the machine itself, among tenants", func(t *testing.T) {
		direct, multi, _ := daemon(t, true)
		if code, body := ask(t, http.MethodPost, direct+"/v1/responses", `{}`, machineToken); body != "Bearer operators-login" {
			t.Errorf("a program here that shows the machine's token gets %d %q", code, body)
		}
		// Claude Code takes a 401 for the end of its own login, and another machine's front goes on to the next box for nothing else.
		if code, body := ask(t, http.MethodPost, direct+"/v1/responses", `{}`, "a login of its own"); code != http.StatusForbidden || !strings.Contains(body, "sr config set token") {
			t.Errorf("a program here without it is not told how to get it: %d %q", code, body)
		}
		if code, body := ask(t, http.MethodPost, relay(t, direct, true)+"/v1/responses", `{}`, "srk_ended"); code != http.StatusUnauthorized {
			t.Errorf("a box's token that has ended gets %d %q through a relay", code, body)
		}
		overSocket := httptest.NewRequest(http.MethodPost, "http://api.anthropic.com/v1/responses", strings.NewReader(`{}`))
		overSocket.RemoteAddr = "127.0.0.1:0"
		overSocket = overSocket.WithContext(ClaudeSocketConnContext(overSocket.Context()))
		answer := httptest.NewRecorder()
		multi.Handler(multi.Base.Handler()).ServeHTTP(answer, overSocket)
		if answer.Body.String() != "Bearer operators-login" {
			t.Errorf("a turn over the Claude socket gets %d %q", answer.Code, answer.Body)
		}
		made := httptest.NewRequest(http.MethodPost, "http://control/_subrouter/tenants", strings.NewReader(`{"name":"beta"}`))
		made.RemoteAddr = "control.sock uid=0 pid=7"
		answer = httptest.NewRecorder()
		if multi.ControlHandler().ServeHTTP(answer, made); answer.Code != http.StatusOK || !strings.Contains(answer.Body.String(), "srt_") {
			t.Errorf("a tenant made over control.sock: %d %q", answer.Code, answer.Body)
		}
	})
	t.Run("the machine itself, with no tenants", func(t *testing.T) {
		direct, _, _ := daemon(t, false)
		if code, body := ask(t, http.MethodPost, direct+"/v1/responses", `{}`, ""); body != "Bearer operators-login" {
			t.Errorf("a program here gets %d %q", code, body)
		}
	})
}

// A relay that reaches the daemon by the machine's own Tailscale address brings no identity: whois names the machine itself.
func TestTailscaleIdentityIsNotTakenFromARelay(t *testing.T) {
	server := Server{Sessions: newSessionStore(t), TailnetAuth: &stubTailnetAuth{allow: true}, MaxBodyBytes: 1024}
	for _, c := range []struct {
		name, from, forwarded string
		want                  int
	}{
		{"another machine", "100.64.0.9:5555", "", http.StatusOK},
		{"a relay on another machine, for somebody else", "100.64.0.9:5555", "198.51.100.7", http.StatusUnauthorized},
	} {
		r := httptest.NewRequest(http.MethodGet, "http://100.64.0.1:31415/_subrouter/sessions", nil)
		r.RemoteAddr = c.from
		if c.forwarded != "" {
			r.Header.Set("X-Forwarded-For", c.forwarded)
		}
		w := httptest.NewRecorder()
		if server.Handler().ServeHTTP(w, r); w.Code != c.want {
			t.Errorf("%s: %d, want %d", c.name, w.Code, c.want)
		}
	}
}

package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/tenant"
)

// adminOriginRequest is what a browser or a program on the daemon's own machine sends: it comes from 127.0.0.1, whichever page made it,
// and what tells them apart is the host that it names and the headers.
func adminOriginRequest(method, path, host string, headers map[string]string) *http.Request {
	req := httptest.NewRequest(method, path, nil)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Host = host
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	return req
}

// A page in a browser gives the daemon of that machine no command and reads nothing from it (PATCHES §29.4), by whichever of the gates:
// that of the commands, of the leases, and of the tenants, which every daemon has. A program there needs no token, and a link in a chat
// opens the board. A tenant's key in the path is no thing that a page has, so there the name of the host counts for nothing: the README
// has tenants come through a web server on the machine.
func TestAWebPageGivesNoCommand(t *testing.T) {
	const here, evil, refused, served = "127.0.0.1:31415", "https://evil.example", http.StatusForbidden, http.StatusOK
	link := func(mode, dest string) map[string]string {
		return map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": mode, "Sec-Fetch-Dest": dest}
	}
	for _, row := range []struct {
		name, method, path, host string
		headers                  map[string]string
		want                     int
	}{
		{"another site", "POST", "/_subrouter/drain", here, map[string]string{"Origin": evil}, refused},
		{"a page without an origin", "POST", "/_subrouter/drain", here, map[string]string{"Origin": "null"}, refused},
		{"another site, by what the browser says of it", "POST", "/_subrouter/rate-limit-reset", "localhost:31415", map[string]string{"Sec-Fetch-Site": "cross-site"}, refused},
		{"another port", "POST", "/_subrouter/drain", "localhost:31415", map[string]string{"Sec-Fetch-Site": "same-site"}, refused},
		{"a name that leads here", "POST", "/_subrouter/drain", "evil.example:31415", nil, refused},
		{"a page under a name that leads here", "POST", "/_subrouter/rate-limit-reset?all=true", "evil.example:31415", map[string]string{"Origin": "http://evil.example:31415", "Sec-Fetch-Site": "same-origin"}, refused},
		{"a button of the board", "POST", "/_subrouter/pool/unpin", here, map[string]string{"Origin": evil, "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "no-cors"}, refused},
		{"a lease", "POST", "/internal/v1/session-leases", here, map[string]string{"Origin": evil}, refused},
		{"a lease, by a name that leads here", "POST", "/internal/v1/session-leases", "evil.example:31415", nil, refused},
		{"a tenant", "POST", "/_subrouter/tenants", here, map[string]string{"Origin": evil, "Sec-Fetch-Site": "cross-site"}, http.StatusUnauthorized},
		{"a tenant, by a name that leads here", "POST", "/_subrouter/tenants", "evil.example:31415", map[string]string{"Origin": "http://evil.example:31415", "Sec-Fetch-Site": "same-origin"}, http.StatusUnauthorized},
		{"the page of a tenant", "GET", "/t/KEY/_subrouter/usage-status", here, map[string]string{"Origin": evil, "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "cors"}, refused},
		{"the page of a tenant, through a web server", "GET", "/t/KEY/_subrouter/usage-status", "sr.hosted.example", nil, served},

		{"a program", "GET", "/_subrouter/drain-status", here, nil, served},
		{"by another name of this machine", "GET", "/_subrouter/drain-status", "LOCALHOST.:31415", nil, served},
		{"by IPv6", "GET", "/_subrouter/drain-status", "[::1]:31415", nil, served},
		{"by another address of this machine", "GET", "/_subrouter/drain-status", "127.0.0.2:31415", nil, served},
		{"a program that names no host", "GET", "/_subrouter/drain-status", "", nil, served},
		{"the board itself", "GET", "/_subrouter/drain-status", here, map[string]string{"Origin": "http://" + here, "Sec-Fetch-Site": "same-origin"}, served},
		{"an address that somebody types", "GET", "/_subrouter/drain-status", "localhost:31415", map[string]string{"Sec-Fetch-Site": "none"}, served},
		{"a program makes a tenant", "POST", "/_subrouter/tenants", here, nil, served},

		{"a link to the dashboard", "GET", "/_subrouter/dashboard", here, link("navigate", "document"), served},
		{"a link to the board", "GET", "/_subrouter/pool", here, link("navigate", "document"), served},
		{"a link to the board under a name that leads here", "GET", "/_subrouter/pool", "evil.example:31415", link("navigate", "document"), refused},
		{"the board in a frame", "GET", "/_subrouter/pool", here, link("navigate", "iframe"), refused},
		{"the board, read by a page", "GET", "/_subrouter/pool", here, link("cors", "empty"), refused},
		{"a form that is sent to the dashboard", "POST", "/_subrouter/dashboard", here, link("navigate", "document"), refused},
		{"a link to what is no page", "GET", "/_subrouter/pool.json", here, link("navigate", "document"), refused},
		{"a link to a button", "GET", "/_subrouter/pool/unpin", here, link("navigate", "document"), refused},
	} {
		t.Run(row.name, func(t *testing.T) {
			base := Server{Sessions: newSessionStore(t), Lifecycle: NewLifecycle(), MaxBodyBytes: 1024}
			registry := tenant.NewRegistry(t.TempDir())
			tenants := 0
			if strings.HasPrefix(row.path, "/t/") {
				_, key, err := registry.Create("there")
				if err != nil {
					t.Fatal(err)
				}
				row.path, tenants = strings.Replace(row.path, "KEY", key, 1), 1
			}
			r, w := adminOriginRequest(row.method, row.path, row.host, row.headers), httptest.NewRecorder()
			r.Body = io.NopCloser(strings.NewReader(`{"name":"made"}`))
			(&MultiTenant{Base: base, Registry: registry}).Handler(base.Handler()).ServeHTTP(w, r)
			now, err := registry.List()
			if row.path == "/_subrouter/tenants" && row.want == served {
				tenants++
			}
			if w.Code != row.want || base.Lifecycle.Draining() || err != nil || len(now) != tenants {
				t.Errorf("%d %s, want %d; the daemon drains: %v, and it has %d tenants (%v)", w.Code, w.Body, row.want, base.Lifecycle.Draining(), len(now), err)
			}
		})
	}
}

// The files of every tenant are read anew beside the command to read those of the operator, before its gate: only for somebody whom that
// gate lets in. The lock of a tenant's folder, which nothing else makes, shows whether it was.
func TestAPageHasNoTenantReadAnew(t *testing.T) {
	base := Server{Sessions: newSessionStore(t), MaxBodyBytes: 1024, AdminToken: "admin-secret"}
	registry := tenant.NewRegistry(t.TempDir())
	handler := (&MultiTenant{Base: base, Registry: registry}).Handler(base.Handler())
	created, key, err := registry.Create("team")
	if err != nil {
		t.Fatal(err)
	}
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/t/"+key+"/_subrouter/usage-status", nil)) // it is opened by that
	lock := filepath.Join(registry.Dir(created.ID), "codex", ".account-import.lock")
	if err := os.Remove(lock); err != nil {
		t.Fatalf("nothing shows that a tenant is read: %v", err)
	}
	for _, row := range []struct {
		headers map[string]string
		want    int
	}{{map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site", "Authorization": "Bearer admin-secret"}, http.StatusForbidden}, {nil, http.StatusUnauthorized}, {bearer("admin-secret"), http.StatusOK}} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, adminOriginRequest(http.MethodPost, "/_subrouter/reload-accounts", "127.0.0.1:31415", row.headers))
		if _, err := os.Stat(lock); (err == nil) != (row.want == http.StatusOK) {
			t.Errorf("with %v: %d %s, and the tenant was read: %v", row.headers, w.Code, w.Body, err == nil)
		}
	}
}

// Until 2026-12-28 a page in a browser on the daemon's machine was served like a program there: its turns went out on the pool's
// logins. And Bedrock was served to every machine that reached it. Programs that work today go on without a token, under each name
// that they have for this machine: a container, and a local proxy that passes on the provider's Host.
func TestAWebPageNeedsATokenForATurn(t *testing.T) {
	const here, page = "127.0.0.1:31415", "https://page.example"
	tokens, checker := newNamedTokenFixture(t)
	self, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	self, _, _ = strings.Cut(self, ".")
	for _, c := range []struct {
		name, method, path, host string
		headers                  map[string]string
		want                     int
	}{
		{"a program", "POST", "/v1/messages", here, nil, 200},
		{"a program in Node", "POST", "/v1/messages", "localhost:31415", map[string]string{"Sec-Fetch-Mode": "cors"}, 200},
		{"a program to Bedrock", "POST", "/bedrock/model/m/invoke", here, nil, 200},
		{"a container", "POST", "/v1/messages", "host.docker.internal:31415", nil, 200},
		{"a container that knows an address", "POST", "/v1/messages", "192.168.65.254:31415", nil, 200},
		{"a local proxy", "POST", "/v1/messages", "api.openai.com", nil, 200},
		{"this machine by its name", "POST", "/v1/messages", self + ":31415", nil, 200},
		{"this machine by its Tailscale name", "POST", "/v1/messages", self + ".tailnet.ts.net", nil, 200},
		{"another site's page", "POST", "/v1/messages", here, map[string]string{"Origin": page, "Sec-Fetch-Site": "cross-site", "Content-Type": "text/plain"}, 403},
		{"another site's page, to Bedrock", "POST", "/bedrock/model/m/invoke", here, map[string]string{"Origin": page}, 403},
		{"another port's page counts tokens", "POST", "/v1/messages/count_tokens", here, map[string]string{"Sec-Fetch-Site": "same-site"}, 403},
		{"a page whose name leads here", "GET", "/v1/models", "page.example:31415", nil, 403},
		{"a page whose name leads here from a network's own server", "POST", "/v1/messages", "api.openai.com:31415", map[string]string{"Origin": "http://api.openai.com:31415"}, 403},
		{"a page with a token", "POST", "/v1/messages", here, map[string]string{"Origin": page, "Sec-Fetch-Site": "cross-site", "Authorization": "Bearer " + tokens.membership}, 200},
		{"what the browser asks before that", "OPTIONS", "/v1/messages", here, map[string]string{"Origin": page, "Sec-Fetch-Site": "cross-site", "Access-Control-Request-Method": "POST"}, 204},
		{"another machine to Bedrock", "POST", "/bedrock/model/m/invoke", "192.168.1.5:31415", nil, 401},
	} {
		t.Run(c.name, func(t *testing.T) {
			provider, at := newIdentityUpstream(t)
			aws := 0
			server := identityServer(t, at, "", false)
			server.AccessTokens = checker
			server.Bedrock = &BedrockConfig{Regions: []string{"us-east-1"}, Credentials: staticBedrockCreds(), Transport: bedrockRoundTripFunc(func(*http.Request) (*http.Response, error) {
				aws++
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody}, nil
			})}
			r := adminOriginRequest(c.method, c.path, c.host, c.headers)
			r.Body = io.NopCloser(strings.NewReader(`{"model":"claude-opus-4-8","messages":[]}`))
			if c.want == http.StatusUnauthorized {
				r.RemoteAddr = "192.168.1.9:5000"
			}
			w := httptest.NewRecorder()
			server.Handler().ServeHTTP(w, r)
			if went := len(provider.seen()) + aws; w.Code != c.want || (went == 1) != (c.want == http.StatusOK) {
				t.Errorf("status %d with %d requests to a provider, want %d: %s", w.Code, went, c.want, w.Body)
			}
		})
	}
}

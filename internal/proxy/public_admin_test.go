package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// The peer role and admin over the public listener (PATCHES §43.1).

// rolePoolServer is the box: namedTokenServer (both static tokens and one
// named token of each role) with two pooled Codex accounts behind upstream and
// the import token set, as serve requires for --public-addr. PublicAdmin is
// off, as it is by default.
func rolePoolServer(t *testing.T, upstream *url.URL) (Server, namedTokenFixture) {
	t.Helper()
	server, fixture := namedTokenServer(t)
	server.Upstream = upstream
	server.Accounts = []accounts.Account{
		{ID: "pooled-owner@example.com", AuthMode: accounts.AuthModeOAuth, Token: "owner-token"},
		{ID: "pooled-second@example.com", AuthMode: accounts.AuthModeOAuth, Token: "second-token"},
	}
	server.Scheduler = selectacct.NewScheduler(nil)
	server.MaxBodyBytes = 1024
	server.AccountImportToken = "import-token"
	return server, fixture
}

func okUpstream(t *testing.T) *url.URL {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(upstream.Close)
	parsed, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// roleRequest serves one request and returns the recorder. The remote address
// is set by hand: an httptest.Server would make every caller loopback, which
// is admin on the private listener whatever it presents.
func roleRequest(handler http.Handler, method, path, remote string, headers map[string]string) *httptest.ResponseRecorder {
	var body *strings.Reader
	if method == http.MethodPost {
		body = strings.NewReader(`{"model":"gpt-5"}`)
	} else {
		body = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, body)
	req.RemoteAddr = remote
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		if key == "Host" {
			req.Host = value
			continue
		}
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

const (
	tailnetRemote = "100.64.0.9:5555"  // a tailnet peer on the private listener, NOT loopback
	publicRemote  = "203.0.113.9:5555" // an internet caller on the public listener
	boxRelay      = "127.0.0.1:5555"   // a relay on the box itself, reaching the public listener
	codeOK        = http.StatusOK      // served
	code401       = http.StatusUnauthorized
	code403       = http.StatusForbidden
	code404       = http.StatusNotFound // not mounted
)

// The peer link's forwards are TARGETED (§31): the deciding daemon names the
// account it ranked, the peer serves that one or refuses it, and the response
// names what served it. A peer token keeps all of that -- it is the static
// proxy token's spend path with a name -- where a membership token has its
// selectors dropped and the account hidden (§43). Calibrated on membership.
func TestPeerTokenKeepsTargetedForwards(t *testing.T) {
	server, tokens := rolePoolServer(t, okUpstream(t))
	public := server.PublicHandler()

	post := func(token, session string, extra map[string]string) *httptest.ResponseRecorder {
		headers := map[string]string{"Authorization": "Bearer " + token, "X-Subrouter-Session": session}
		for key, value := range extra {
			headers[key] = value
		}
		return roleRequest(public, http.MethodPost, "/v1/responses", publicRemote, headers)
	}

	// Calibration: membership is refused the pin and told nothing.
	if rec := post(tokens.membership, "m-target", map[string]string{remotePoolTargetAccountHeader: "guess@example.com"}); rec.Code != codeOK ||
		rec.Header().Get(subrouterAccountHeader) != "" {
		t.Fatalf("calibration: membership target probe = %d, account %q", rec.Code, rec.Header().Get(subrouterAccountHeader))
	}

	rec := post(tokens.peer, "p-target", map[string]string{remotePoolTargetAccountHeader: "pooled-second@example.com"})
	if rec.Code != codeOK || rec.Header().Get(subrouterAccountHeader) != "pooled-second@example.com" {
		t.Fatalf("peer targeted forward = %d served by %q, want 200 from pooled-second@example.com",
			rec.Code, rec.Header().Get(subrouterAccountHeader))
	}
	if rec := post(tokens.peer, "p-guess", map[string]string{remotePoolTargetAccountHeader: "guess@example.com"}); rec.Code != http.StatusConflict {
		t.Fatalf("peer target naming no pooled account = %d, want 409: the peer serves the named account or refuses it", rec.Code)
	}
}

// Flag OFF, the public listener mounts no private route, for any credential
// -- the §43 property, now also asserted for the peer role and for the routes
// the flag would mount. Flag ON, it mounts exactly the routes marked
// publicAdmin: every other private route is still 404 even to a named admin
// token, and a marked one refuses every credential but that token with 401.
func TestPublicAdminMountsOnlyTheMarkedRoutes(t *testing.T) {
	server, tokens := rolePoolServer(t, okUpstream(t))
	withFlag := server
	withFlag.PublicAdmin = true
	off, on := server.PublicHandler(), withFlag.PublicHandler()
	others := map[string]map[string]string{
		"static admin":     bearer("admin-token"),
		"static admin hdr": {"X-Subrouter-Admin-Token": "admin-token"},
		"static proxy":     bearer("proxy-token"),
		"import token":     {"X-Subrouter-Account-Import-Token": "import-token"},
		"import bearer":    bearer("import-token"),
		"membership":       bearer(tokens.membership),
		"peer":             bearer(tokens.peer),
		"none":             nil,
	}
	marked := 0
	for _, route := range server.normalized().routeTable() {
		if route.public {
			continue
		}
		path := route.pattern
		if strings.HasSuffix(path, "/") {
			path += "probe"
		}
		for name, headers := range others {
			if got := roleRequest(off, http.MethodGet, path, publicRemote, headers).Code; got != code404 {
				t.Errorf("flag off: GET %s with %s = %d, want 404 (not mounted)", path, name, got)
			}
		}
		if got := roleRequest(off, http.MethodGet, path, publicRemote, bearer(tokens.admin)).Code; got != code404 {
			t.Errorf("flag off: GET %s with the named admin token = %d, want 404", path, got)
		}
		if !route.publicAdmin {
			if got := roleRequest(on, http.MethodGet, path, publicRemote, bearer(tokens.admin)).Code; got != code404 {
				t.Errorf("flag on: unmarked GET %s with the named admin token = %d, want 404", path, got)
			}
			continue
		}
		marked++
		for name, headers := range others {
			for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
				if got := roleRequest(on, method, path, publicRemote, headers).Code; got != code401 {
					t.Errorf("flag on: %s %s with %s = %d, want 401: only a named admin token opens it", method, path, name, got)
				}
			}
		}
		// Past the gate, the named admin token gets what it gets privately
		// (a handler's own 404 or 405 included).
		got := roleRequest(on, http.MethodGet, path, publicRemote, bearer(tokens.admin)).Code
		want := roleRequest(server.Handler(), http.MethodGet, path, tailnetRemote, bearer(tokens.admin)).Code
		if got == code401 || got != want {
			t.Errorf("flag on: GET %s with the named admin token = %d, want %d as on the private listener", path, got, want)
		}
	}
	if marked == 0 {
		t.Fatal("no route is marked publicAdmin: the flag would mount nothing")
	}
	// The routes whose gates grant on network position, prove same-machine
	// possession or relay a peer's roster stay off the public listener.
	for _, path := range []string{
		"/internal/v1/session-leases", "/_subrouter/stream-stats",
		"/_subrouter/reload-accounts",
		"/_subrouter/pool", "/_subrouter/pool.json", "/_subrouter/pool/pin", "/_subrouter/dashboard",
		PeersUsageStatusPath,
	} {
		if got := roleRequest(on, http.MethodGet, path, publicRemote, bearer(tokens.admin)).Code; got != code404 {
			t.Errorf("flag on: GET %s with the named admin token = %d, want 404", path, got)
		}
	}
}

// The browser checks (PATCHES §29) run on every public admin grant: a page
// the browser labels cross-site, or whose Origin is not the Host it reached,
// is refused even carrying a named admin token. That includes the routes the
// import gate serves (account-import, qwen-console, the account DELETE), which
// do not go through requireAdmin, and the roster routes, where a named admin
// token presented as the bearer beside a junk X-Subrouter-Admin-Token must not
// slip past the admin handler into the public one.
func TestPublicAdminKeepsTheBrowserChecks(t *testing.T) {
	server, tokens := rolePoolServer(t, okUpstream(t))
	server.PublicAdmin = true
	on := server.PublicHandler()
	probes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/_subrouter/sessions"},
		{http.MethodGet, "/_subrouter/usage-status"},
		{http.MethodGet, "/_subrouter/accounts"},
		{http.MethodPost, "/_subrouter/account-import"},
		{http.MethodPost, "/_subrouter/qwen-console"},
		{http.MethodDelete, "/_subrouter/accounts?account=x&confirm=x"},
	}
	for _, probe := range probes {
		// Calibration: the same token with no browser metadata is past the gate.
		if got := roleRequest(on, probe.method, probe.path, publicRemote, bearer(tokens.admin)).Code; got == code401 || got == code403 {
			t.Fatalf("calibration: named admin %s %s = %d, want it past the gate", probe.method, probe.path, got)
		}
	}
	for name, extra := range map[string]map[string]string{
		"cross-site":     {"Sec-Fetch-Site": "cross-site"},
		"foreign origin": {"Origin": "https://evil.example"},
	} {
		for _, split := range []bool{false, true} {
			headers := map[string]string{"Authorization": "Bearer " + tokens.admin}
			label := name
			if split {
				headers[adminTokenHeader] = "x"
				label += ", admin header junk"
			}
			for key, value := range extra {
				headers[key] = value
			}
			for _, probe := range probes {
				if got := roleRequest(on, probe.method, probe.path, publicRemote, headers).Code; got != code401 {
					t.Errorf("flag on: %s %s %s with the named admin token = %d, want 401", label, probe.method, probe.path, got)
				}
			}
		}
	}
}

// The limiter keys on the credential, before any gate runs. The admin gate
// reads X-Subrouter-Admin-Token first, so a request carrying the real token
// there and a fresh junk bearer on every call must still be charged to the
// real token: every credential a request presents is charged. Calibrated: a
// different real credential is not throttled by it.
func TestPublicAdminRateLimitIsNotResetByAJunkBearer(t *testing.T) {
	server, tokens := rolePoolServer(t, okUpstream(t))
	server.PublicAdmin = true
	server.PublicRateLimit = RateLimitEnforce
	on := server.PublicHandler()
	limited := false
	for i := 0; i < 2*int(publicRateBurst) && !limited; i++ {
		headers := map[string]string{adminTokenHeader: tokens.admin, "Authorization": fmt.Sprintf("Bearer junk-%d", i)}
		switch got := roleRequest(on, http.MethodGet, "/_subrouter/drain-status", publicRemote, headers).Code; got {
		case http.StatusTooManyRequests:
			limited = true
		case codeOK:
		default:
			t.Fatalf("request %d = %d", i, got)
		}
	}
	if !limited {
		t.Fatalf("%d public admin requests, each with a new junk bearer, were never limited", 2*int(publicRateBurst))
	}
	if got := roleRequest(on, http.MethodGet, "/_subrouter/usage-status", publicRemote, bearer(tokens.peer)).Code; got != codeOK {
		t.Fatalf("the peer token, a different principal, = %d after the admin token was limited, want 200", got)
	}
}

package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// The address that the internet reaches (serve --public-addr). Who may do what at the routes that everybody knows is in
// testdata/callers.txt; here is what holds for each route that somebody adds.

func testServer(t *testing.T) Server {
	t.Helper()
	return Server{Sessions: newSessionStore(t), AdminToken: "admin-token"}
}

// rolePoolServer is a box with every shared token and a named one of each role, and two accounts behind upstream.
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
	return mustParseURL(t, upstream.URL)
}

// roleRequest asks handler as a caller at remote. Over a real connection every caller would come from this machine.
func roleRequest(handler http.Handler, method, path, remote string, headers map[string]string) *httptest.ResponseRecorder {
	body := ""
	if method == http.MethodPost {
		body = `{"model":"gpt-5"}`
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr = remote
	r.Header.Set("Content-Type", "application/json")
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

const (
	tailnetRemote = "100.64.0.9:5555"  // another machine of the owner's, at the private address
	publicRemote  = "203.0.113.9:5555" // somebody on the internet
	boxRelay      = "127.0.0.1:5555"   // a relay on the box itself, which may bring anybody
)

// A route that somebody adds is not open to the internet before he writes it down here, whatever he marks it as, and whoever asks
// for it: an administrator, somebody on the box itself, or anybody at a daemon that has no administrator, where the private address
// takes everybody for one (owner decision 8 of the merge of 2026-09).
func TestTheInternetReachesOnlyWhatIsListedHere(t *testing.T) {
	open := map[string]bool{"/": true, "/_subrouter/health": true, "/_subrouter/ready": true, "/_subrouter/accounts": true, "/_subrouter/usage-status": true,
		AccountLedgerPath: true} // and four for another box alone (offer, place, whose, client-tokens), which are not there for anybody else
	// With public_admin these take the token of a named administrator, and no other credential. Never the transcripts (the owner,
	// 2026-09-29).
	commands := map[string]bool{"/_subrouter/accounts": true, "/_subrouter/usage-status": true, AccountLedgerPath: true}
	for _, path := range []string{"drain", "drain-status", "resume", "account-status", "qwen-console", "rate-limit-reset", "reset-credits", "account-import",
		"sessions", "bedrock-cost", "azure-codex-cost"} {
		commands["/_subrouter/"+path] = true
	}
	commands[ClaudeResetPath], commands[FirstPath] = true, true

	box, tokens := rolePoolServer(t, okUpstream(t))
	withAdmin := box
	withAdmin.PublicAdmin = true
	nobody := Server{Sessions: newSessionStore(t), LocalProxyToken: "proxy-token"}
	nobodyWithAdmin := nobody
	nobodyWithAdmin.PublicAdmin = true
	for name, daemon := range map[string]struct {
		server Server
		caller map[string]string
	}{
		"a box":                     {box, bearer(tokens.admin)},
		"a box with public_admin":   {withAdmin, bearer(tokens.admin)},
		"no administrator is known": {nobody, nil},
		"no administrator is known, with public_admin": {nobodyWithAdmin, nil},
	} {
		public, private := daemon.server.PublicHandler(), daemon.server.Handler()
		for _, route := range daemon.server.normalized().routeTable() {
			path := route.pattern
			if path != "/" && strings.HasSuffix(path, "/") {
				path += "probe"
			}
			command := daemon.server.PublicAdmin && commands[route.pattern]
			for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
				for _, remote := range []string{publicRemote, boxRelay} {
					if got := roleRequest(public, method, path, remote, daemon.caller).Code; got != http.StatusNotFound && !open[route.pattern] && !command {
						t.Errorf("%s: %s %s from %s is answered %d, want 404", name, method, path, remote, got)
					}
				}
				if !command {
					continue
				}
				for _, other := range []map[string]string{nil, bearer("admin-token"), {adminTokenHeader: "admin-token"}, bearer("import-token"),
					{"X-Subrouter-Account-Import-Token": "import-token"}, bearer(tokens.membership)} {
					if got := roleRequest(public, method, path, publicRemote, other).Code; got/100 == 2 {
						t.Errorf("%s: %s %s does it for %v", name, method, path, other)
					}
				}
			}
			if command && daemon.caller != nil {
				got, want := roleRequest(public, http.MethodGet, path, publicRemote, daemon.caller).Code, roleRequest(private, http.MethodGet, path, tailnetRemote, daemon.caller).Code
				if got != want {
					t.Errorf("%s: GET %s is answered %d to an administrator, and %d at the private address", name, path, got, want)
				}
			}
		}
	}
}

// With public_admin a page in an administrator's browser gets no command through, not even with a second header beside the token,
// which once led past the check at the lists of accounts (PATCHES §29).
func TestPublicAdminKeepsTheBrowserChecks(t *testing.T) {
	server, tokens := rolePoolServer(t, okUpstream(t))
	server.PublicAdmin = true
	public := server.PublicHandler()
	for _, probe := range [][2]string{{"GET", "/_subrouter/sessions"}, {"GET", "/_subrouter/usage-status"}, {"GET", "/_subrouter/accounts"},
		{"POST", "/_subrouter/account-import"}, {"POST", "/_subrouter/qwen-console"}, {"DELETE", "/_subrouter/accounts?account=x&confirm=x"}} {
		for _, page := range []map[string]string{nil, {"Sec-Fetch-Site": "cross-site"}, {"Origin": "https://evil.example"},
			{"Sec-Fetch-Site": "cross-site", adminTokenHeader: "x"}, {"Origin": "https://evil.example", adminTokenHeader: "x"}} {
			headers := bearer(tokens.admin)
			for name, value := range page {
				headers[name] = value
			}
			if got := roleRequest(public, probe[0], probe[1], publicRemote, headers).Code; (got == http.StatusUnauthorized) != (page != nil) || got == http.StatusForbidden {
				t.Errorf("%s %s with %v is answered %d", probe[0], probe[1], page, got)
			}
		}
	}
}

// Both addresses say the same of the daemon, but for whether a login can be brought in there (owner decision 6 of the merge of 2026-09): the public one is served from a copy without
// its tokens, which would call itself open. So do the paths at the root that agents try. OpenAI answered those with a page of
// Cloudflare on an account of the pool (2026-10-14), and they take a token first.
func TestHealthDescribesTheConfiguredDaemonAtEachAddress(t *testing.T) {
	server := Server{Sessions: newSessionStore(t), AdminToken: "admin-token", AccountImportToken: "import-token", LocalProxyToken: "proxy-token", MaxBodyBytes: 1 << 20}
	var want map[string]any
	for name, listener := range map[string]http.Handler{"private": server.Handler(), "public": server.PublicHandler()} {
		for path, token := range map[string]string{"/_subrouter/health": "", "/": "proxy-token", "/health": "proxy-token", "/healthz": "proxy-token",
			"/v1/health": "proxy-token", "/status": "proxy-token"} {
			w := roleRequest(listener, http.MethodGet, path, publicRemote, bearer(token))
			var got map[string]any
			err := json.Unmarshal(w.Body.Bytes(), &got)
			if got["account_import"] != map[string]any{"private": "enabled", "public": "disabled"}[name] { // the shared token does not count there
				t.Errorf("%s %s says that a login can be brought in: %v", name, path, got["account_import"])
			}
			delete(got, "account_import")
			if err != nil || w.Code != http.StatusOK || got["auth"] != "token" || want != nil && !reflect.DeepEqual(got, want) {
				t.Errorf("%s %s is answered %d %s, and elsewhere %v", name, path, w.Code, w.Body, want)
			}
			want = got
			if token != "" && roleRequest(listener, http.MethodGet, path, publicRemote, nil).Code == http.StatusOK {
				t.Errorf("%s %s asks for no token", name, path)
			}
		}
	}
}

// Another box names the account that it chose, and gets that one or a refusal. A client's token may not name one, and is not told
// which one served it.
func TestPeerTokenKeepsTargetedForwards(t *testing.T) {
	server, tokens := rolePoolServer(t, okUpstream(t))
	public := server.PublicHandler()
	for _, c := range []struct {
		name, token, account string
		code                 int
		served               string
	}{
		{"a box", tokens.peer, "pooled-second@example.com", http.StatusOK, "pooled-second@example.com"},
		{"a box, for an account that is not here", tokens.peer, "guess@example.com", http.StatusConflict, ""},
		{"a client", tokens.membership, "guess@example.com", http.StatusOK, ""},
	} {
		headers := bearer(c.token)
		headers["X-Subrouter-Session"], headers[remotePoolTargetAccountHeader] = c.name, c.account
		w := roleRequest(public, http.MethodPost, "/v1/responses", publicRemote, headers)
		if served := w.Header().Get(subrouterAccountHeader); w.Code != c.code || c.code == http.StatusOK && served != c.served {
			t.Errorf("%s: %d by %q, want %d by %q", c.name, w.Code, served, c.code, c.served)
		}
	}
}

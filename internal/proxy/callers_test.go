package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/stackauth"
	"github.com/discordwell/subrouter/internal/tailnet"
	"github.com/discordwell/subrouter/internal/tenant"
	"github.com/discordwell/subrouter/selectacct"
)

var updateCallers = flag.Bool("update-callers", false, "write testdata/callers.txt anew; read every line that changes")

// What a caller asks for, each at a route that says what the gate says and does nothing else.
var callerAsks = []struct {
	letter       string
	method, path string
	granted      []int
}{
	{"T", "HEAD", "/", []int{204}},                           // a turn, by the probe of the same gate
	{"A", "GET", "/_subrouter/sessions", []int{200}},         // an admin route that a public address may have
	{"L", "GET", "/_subrouter/token-usage", []int{200, 404}}, // an admin route of the private address alone
	{"U", "GET", "/_subrouter/usage-status", []int{200}},     // what a peer ranks this pool on
	{"R", "GET", "/_subrouter/accounts", []int{200}},         // the roster
	{"I", "POST", "/_subrouter/account-import", []int{503}},  // a login for this pool; there is no store here
	{"C", "POST", ClaudeResetPath, []int{500}},               // the claim of a reset; no store here either
}

// callerPools is what tokens a daemon knows.
func callerPools(t *testing.T) (names []string, pools map[string]Server, secrets map[string]string) {
	t.Helper()
	secrets = map[string]string{"nothing": "", "an empty bearer": " ", "a wrong token": "srk_" + strings.Repeat("0", 64),
		"shared proxy": "the-shared-proxy-token", "shared admin": "the-shared-admin-token", "import": "the-import-token"}
	pools = map[string]Server{}
	base := func(tokens *accesstoken.Checker) Server {
		return Server{
			Sessions: newSessionStore(t), AccessTokens: tokens, MaxBodyBytes: 1 << 20,
			Accounts: []accounts.Account{{ID: "pooled@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "t"}},
		}
	}
	add := func(name string, s Server) { names = append(names, name); pools[name] = s }
	shared := func(s Server) Server {
		s.LocalProxyToken, s.AdminToken, s.AccountImportToken = secrets["shared proxy"], secrets["shared admin"], secrets["import"]
		return s
	}
	store := func(rows ...string) *accesstoken.Checker {
		at := time.Now()
		file := accesstoken.Store{Path: accesstoken.PathIn(t.TempDir()), Now: func() time.Time { return at }}
		for _, row := range rows {
			state, role, _ := strings.Cut(row, " ")
			at = time.Now()
			if state == "expired" {
				at = at.Add(-2 * time.Hour)
			}
			secret, _, err := file.Mint(role+"-"+state, accesstoken.Role(role), at.Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			if state == "revoked" {
				if _, err := file.Revoke(role + "-" + state); err != nil {
					t.Fatal(err)
				}
			}
			if secrets[row] == "" {
				secrets[row] = secret
			}
		}
		return accesstoken.NewChecker(file.Path, nil)
	}
	all := store("live admin", "live peer", "live membership", "revoked admin", "expired admin")
	add("no token at all", base(nil))
	add("shared tokens and rows, a box today", shared(base(all)))
	add("rows alone, a box after the import", base(all))
	add("rows without an administrator", base(store("other peer", "other membership")))
	add("a revoked administrator alone", base(store("revoked admin")))
	add("an expired administrator alone", base(store("expired admin")))
	importing := base(nil)
	importing.AccountImportToken = secrets["import"]
	add("an import token alone", importing)
	broken := filepath.Join(t.TempDir(), accesstoken.FileName)
	if err := os.WriteFile(broken, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	add("a token file that cannot be read", base(accesstoken.NewChecker(broken, nil)))
	add("a token file that cannot be read, beside shared tokens", shared(base(accesstoken.NewChecker(broken, nil))))
	public := shared(base(all))
	public.PublicAdmin = true
	add("shared tokens and rows, public_admin on", public)
	public.LocalProxyToken, public.AdminToken, public.AccountImportToken = "", "", ""
	add("rows alone, public_admin on", public)
	return names, pools, secrets
}

// callerStands is where a caller stands: at which of the two addresses it comes in, from where, and to which address of ours.
var callerStands = []struct {
	name     string
	public   bool
	from, to string
	host     string
}{
	{name: "here", from: "127.0.0.1:50000", to: "127.0.0.1:31415", host: "127.0.0.1:31415"},
	{name: "a web page here", from: "127.0.0.1:50000", to: "127.0.0.1:31415", host: "evil.example:31415"},
	{name: "tailnet, private", from: "100.64.0.9:50000", to: "100.64.0.1:31415", host: "100.64.0.1:31415"},
	{name: "this network, private", from: "192.168.1.9:50000", to: "192.168.1.2:31415", host: "192.168.1.2:31415"},
	{name: "tailnet, public", public: true, from: "100.64.0.9:50000", to: "100.64.0.1:31416", host: "100.64.0.1:31416"},
	{name: "internet, public", public: true, from: "198.51.100.7:50000", to: "203.0.113.5:31416", host: "203.0.113.5:31416"},
	{name: "internet, public, by a tailnet source", public: true, from: "100.64.0.9:50000", to: "203.0.113.5:31416", host: "203.0.113.5:31416"},
	{name: "this machine, public", public: true, from: "127.0.0.1:50000", to: "127.0.0.1:31416", host: "127.0.0.1:31416"},
	{name: "this machine, public, by its tailnet address", public: true, from: "100.64.0.1:50000", to: "100.64.0.1:31416", host: "100.64.0.1:31416"},
}

// TestWhoMayDoWhat asks the gate everything: each set of tokens, each place, each credential, each thing to ask for. What it
// answered on 2026-12-23 stands in testdata/callers.txt, a letter for each thing that is granted.
// Nothing else hears it when a person whom Tailscale names may no longer bring in a login.
func TestWhoMayDoWhat(t *testing.T) {
	onTailnetForTest(t, true)
	names, pools, secrets := callerPools(t)
	presents := []string{"nothing", "an empty bearer", "a wrong token", "shared proxy", "shared admin", "import",
		"live admin", "live peer", "live membership", "revoked admin", "expired admin"}
	var got strings.Builder
	for _, name := range names {
		private, public := pools[name].Handler(), pools[name].PublicHandler()
		fmt.Fprintf(&got, "== %s\n", name)
		for _, stand := range callerStands {
			fmt.Fprintf(&got, "%s:", stand.name)
			handler := private
			if stand.public {
				handler = public
			}
			for _, present := range presents {
				granted := ""
				for _, ask := range callerAsks {
					r := httptest.NewRequest(ask.method, "http://"+stand.host+ask.path, nil)
					r.RemoteAddr, r.Host = stand.from, stand.host
					local, err := net.ResolveTCPAddr("tcp", stand.to)
					if err != nil {
						t.Fatal(err)
					}
					r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, net.Addr(local)))
					if secrets[present] != "" {
						r.Header.Set("Authorization", "Bearer "+secrets[present])
					}
					w := httptest.NewRecorder()
					handler.ServeHTTP(w, r)
					switch {
					case w.Code == http.StatusNotFound && stand.public, w.Code == http.StatusUnauthorized, w.Code == http.StatusForbidden:
					case func() bool {
						for _, code := range ask.granted {
							if w.Code == code {
								return true
							}
						}
						return false
					}():
						granted += ask.letter
					default:
						t.Errorf("%s, %s, %s: %s %s answers %d %q", name, stand.name, present, ask.method, ask.path, w.Code, w.Body)
					}
				}
				if granted == "" {
					granted = "-"
				}
				fmt.Fprintf(&got, " %s=%s", strings.ReplaceAll(present, " ", "_"), granted)
			}
			got.WriteByte('\n')
		}
	}
	got.WriteString(everyDoor(t))
	const file = "testdata/callers.txt"
	if *updateCallers {
		if err := os.WriteFile(file, []byte(got.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	wantLines, gotLines := strings.Split(string(want), "\n"), strings.Split(got.String(), "\n")
	section := ""
	for i := range max(len(wantLines), len(gotLines)) {
		var w, g string
		if i < len(wantLines) {
			w = wantLines[i]
		}
		if i < len(gotLines) {
			g = gotLines[i]
		}
		if strings.HasPrefix(g, "==") {
			section = g
		}
		if w != g {
			t.Errorf("%s\n want %s\n  got %s", section, w, g)
		}
	}
}

// doorAsks is what the second half of testdata/callers.txt asks for: at least one route behind each gate.
var doorAsks = []struct{ letter, method, path, body string }{
	{"T", "POST", "/v1/responses", `{"model":"gpt-5.4"}`},                  // a turn, in small when the answer hides which account served it
	{"A", "GET", "/_subrouter/sessions", ""},                               // a page of an administrator, which a public address may have
	{"L", "GET", "/_subrouter/traffic", ""},                                // one of the private address alone
	{"U", "GET", "/_subrouter/usage-status", ""},                           // what a box ranks this pool on
	{"R", "GET", "/_subrouter/accounts", ""},                               // the accounts
	{"I", "POST", "/_subrouter/account-import", "{}"},                      // a login for this pool
	{"X", "DELETE", "/_subrouter/accounts", ""},                            // taking one out
	{"C", "POST", ClaudeResetPath, ""},                                     // the claim of a reset
	{"D", "POST", "/_subrouter/drain", ""},                                 // no more work here
	{"H", "GET", PeersUsageStatusPath, ""},                                 // a page for this machine alone
	{"W", "POST", "/_subrouter/pool/unpin", "{}"},                          // a write of the board
	{"Y", "POST", "/_subrouter/reload-accounts", ""},                       // the accounts read anew
	{"S", "POST", "/internal/v1/session-leases", "{}"},                     // a lease for a sandbox
	{"O", "POST", offerPath, "x"},                                          // what a box asks this one for a chat
	{"K", "GET", clientTokensPath, ""},                                     // the hashes of the clients' tokens
	{"B", "POST", "/bedrock/model/x/invoke", "{}"},                         // a turn through the gateway for Bedrock, and an ordinary one at the public address
	{"N", "GET", "/_subrouter/tenants", ""},                                // the tenants
	{"E", "POST", "/_subrouter/auth/stack", `{"teamId":"t"}`},              // the key of a tenant for a login at Stack
	{"F", "DELETE", "/_subrouter/auth/stack/tenant", `{"teamId":"other"}`}, // the end of a tenant
}

// testCaller comes to a daemon with some headers, and with a tenant's key in the path when under is one.
type testCaller struct {
	name   string
	header map[string]string
	under  string
}

// askDoors is what handler grants of asks, as letters, and then what it refuses, by the status that it refuses with.
func askDoors(handler http.Handler, asks, under, from, to, host string, headers ...map[string]string) string {
	granted, refused := "", map[int]string{}
	for _, ask := range doorAsks {
		if !strings.Contains(asks, ask.letter) {
			continue
		}
		r := httptest.NewRequest(ask.method, "http://"+host+under+ask.path, strings.NewReader(ask.body))
		r.RemoteAddr = from
		if local, err := net.ResolveTCPAddr("tcp", to); err == nil {
			r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, net.Addr(local)))
		}
		r.Header.Set("Content-Type", "application/json")
		for _, header := range headers {
			for name, value := range header {
				r.Header.Set(name, value)
			}
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		switch letter := ask.letter; {
		case w.Code == http.StatusUnauthorized, w.Code == http.StatusForbidden, w.Code == http.StatusNotFound:
			refused[w.Code] += letter
		case letter == "T" && w.Header().Get(subrouterAccountHeader) == "":
			granted += "t"
		default:
			granted += letter
		}
	}
	for _, code := range slices.Sorted(maps.Keys(refused)) {
		granted += fmt.Sprintf(" %d:%s", code, refused[code])
	}
	return strings.TrimSpace(granted)
}

// everyDoor is the second half of testdata/callers.txt: daemons with every setting that opens a door, every place, and callers with
// two credentials in one request. Callers who get the same stand in one line.
func everyDoor(t *testing.T) string {
	var out strings.Builder
	upstream := okUpstream(t)
	in := func(name, value string) map[string]string { return map[string]string{name: value} }
	pool := func(tokens *accesstoken.Checker) Server {
		return Server{Upstream: upstream, Sessions: newSessionStore(t), Scheduler: selectacct.NewScheduler(nil), MaxBodyBytes: 1024, AccessTokens: tokens,
			Accounts: []accounts.Account{{ID: "pooled@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "t", AccountID: "a"}},
			Bedrock: &BedrockConfig{Regions: []string{"us-east-1"}, Credentials: staticBedrockCreds(), Transport: bedrockRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: http.Header{}}, nil
			})}}
	}
	tokens, checker := newNamedTokenFixture(t)
	gone, _, err := tokens.store.Mint("gone", accesstoken.RoleAdmin, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tokens.store.Revoke("gone"); err != nil {
		t.Fatal(err)
	}
	callers := []testCaller{
		{name: "nothing"},
		{name: "a wrong token", header: bearer(accesstoken.Prefix + strings.Repeat("0", 64))},
		{name: "an administrator", header: bearer(tokens.admin)},
		{name: "an administrator, in the header for it", header: in(adminTokenHeader, tokens.admin)},
		{name: "a box", header: bearer(tokens.peer)},
		{name: "a client", header: bearer(tokens.membership)},
		{name: "a revoked administrator", header: bearer(gone)},
		{name: "a client who shows an administrator's token too", header: map[string]string{"Authorization": "Bearer " + tokens.membership, adminTokenHeader: tokens.admin}},
		{name: "a box that shows an administrator's token too", header: map[string]string{"Authorization": "Bearer " + tokens.peer, adminTokenHeader: tokens.admin}},
		{name: "an administrator who shows a wrong token in the header for it", header: map[string]string{"Authorization": "Bearer " + tokens.admin, adminTokenHeader: "x"}},
		{name: "the shared proxy token", header: bearer("the-shared-proxy-token")},
		{name: "the shared administrator's token", header: bearer("the-shared-admin-token")},
		{name: "the import token", header: in("X-Subrouter-Account-Import-Token", "the-import-token")},
		{name: "the token of config.json", header: bearer("the-machines-token")},
		{name: "the token of the Bedrock gateway", header: bearer("the-gateway-token")},
	}
	places := []struct {
		name, handler, from, to, host string
		marks                         map[string]string
	}{
		{"here", "private", "127.0.0.1:50000", "127.0.0.1:31415", "127.0.0.1:31415", nil},
		{"here, by a relay that names its caller", "private", "127.0.0.1:50000", "127.0.0.1:31415", "127.0.0.1:31415", map[string]string{"X-Forwarded-For": "198.51.100.7"}},
		{"here, on a Unix socket", "private", "@", "", "localhost", nil},
		{"here, a page of another site", "private", "127.0.0.1:50000", "127.0.0.1:31415", "127.0.0.1:31415", map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}},
		{"here, a page that took our address for its own name", "private", "127.0.0.1:50000", "127.0.0.1:31415", "evil.example:31415", nil},
		{"tailnet, private", "private", "100.64.0.9:50000", "100.64.0.1:31415", "100.64.0.1:31415", nil},
		{"tailnet, private, a machine that tailscale_access does not name", "private", "100.64.0.8:50000", "100.64.0.1:31415", "100.64.0.1:31415", nil},
		{"tailnet, private, a page of another site", "private", "100.64.0.9:50000", "100.64.0.1:31415", "100.64.0.1:31415", map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}},
		{"tailnet, public", "public", "100.64.0.9:50000", "100.64.0.1:31416", "100.64.0.1:31416", nil},
		{"internet, public", "public", "198.51.100.7:50000", "203.0.113.5:31416", "203.0.113.5:31416", nil},
		{"this machine, public", "public", "127.0.0.1:50000", "127.0.0.1:31416", "127.0.0.1:31416", nil},
		{"control.sock", "control", "control.sock uid=0 pid=7", "", "localhost", nil},
		{"control.sock, a page of another site", "control", "control.sock uid=0 pid=7", "", "localhost", map[string]string{"Origin": "https://evil.example"}},
		{"drain.sock", "drain", "@", "", "localhost", nil},
	}
	const plainBox = "a box"
	plain := map[string]string{}
	table := func(name string, doors map[string]http.Handler, asks string, stands int, callers []testCaller, life *Lifecycle) {
		fmt.Fprintf(&out, "\n== %s\n", name)
		for _, place := range places[:stands] {
			who, order := map[string][]string{}, []string{}
			for _, caller := range callers {
				got := askDoors(doors[place.handler], asks, caller.under, place.from, place.to, place.host, place.marks, caller.header)
				_ = life.Resume()
				if who[got] == nil {
					order = append(order, got)
				}
				who[got] = append(who[got], caller.name)
			}
			lines := ""
			for _, got := range order {
				names := strings.Join(who[got], "; ")
				if len(order) == 1 {
					names = "everybody"
				}
				lines += fmt.Sprintf("    %-40s %s\n", got, names)
			}
			if name == plainBox {
				plain[place.name] = lines
			} else if lines == plain[place.name] {
				lines = "    as at a box\n"
			}
			out.WriteString(place.name + "\n" + lines)
		}
	}
	daemon := func(name string, s Server) {
		s.Lifecycle = NewLifecycle()
		s = s.normalized()
		doors := map[string]http.Handler{"private": s.Handler(), "public": s.PublicHandler(), "control": s.ControlHandler(), "drain": s.DrainSocketHandler(nil)}
		var more []testCaller
		if s.AccessTokens != nil {
			r := newSessionLeaseRequest(t, "codex", "openai/gpt-5.4")
			r.RemoteAddr = "100.64.0.9:50000"
			r.Header.Set("Authorization", "Bearer "+tokens.admin)
			w, lease := httptest.NewRecorder(), sessionLeaseResponse{}
			if doors["private"].ServeHTTP(w, r); w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &lease) != nil {
				t.Fatalf("%s: a lease is answered with %d %s", name, w.Code, w.Body)
			}
			more = append(more, testCaller{name: "a lease", header: bearer(lease.Environment["CLOUDMUX_SUBROUTER_LEASE_TOKEN"])})
		}
		table(name, doors, "TALURIXCDHWYSOKB", len(places), slices.Concat(callers, more), s.Lifecycle)
	}
	other := httptest.NewServer(asDaemon(http.NotFoundHandler()))
	defer other.Close()
	box := func() Server {
		s := pool(checker)
		s.SharedClients = &SharedClients{Store: tokens.store}
		s.PeerSet = boxes(boxOf(config.Box{Name: "other", Address: other.URL, SharesClients: true}))
		return s
	}
	out.WriteString("\nEvery door, each set of tokens and settings, and callers with two credentials. First what is granted, then what is refused and how.\n")
	for _, ask := range doorAsks {
		fmt.Fprintf(&out, "%s %s %s\n", ask.letter, ask.method, ask.path)
	}
	daemon("no token at all", pool(nil))
	asked := pool(nil)
	asked.MachineTokens = func() (bool, []string) { return true, []string{"the-machines-token"} }
	asked.Bedrock.GatewayToken = "the-gateway-token"
	daemon("a token in config.json, and one for Bedrock", asked)
	daemon(plainBox, box())
	named := box()
	named.MachineTokens = func() (bool, []string) { return true, []string{tokens.admin, tokens.peer, tokens.membership} }
	daemon("a box whose config.json has named an administrator's, a box's and a client's token as its own", named)
	open := box()
	open.PublicAdmin = true
	daemon("a box with public_admin", open)
	all := box()
	all.AllowUnauthenticatedProxy = true
	daemon("a box with --allow-unauthenticated-proxy", all)
	byName := box()
	byName.TailnetAuth = tailnetOf{address: "100.64.0.9:50000"}
	daemon("a box with tailscale_access", byName)
	leasing := box()
	leasing.RequireSessionLease = true
	daemon("a box that takes turns with a lease alone", leasing)

	// A server of tenants: its shared tokens, the keys of its tenants, and the logins at Stack.
	base := pool(nil)
	base.LocalProxyToken, base.AdminToken, base.AccountImportToken = "the-shared-proxy-token", "the-shared-admin-token", "the-import-token"
	base.Lifecycle = NewLifecycle()
	base = base.normalized()
	registry := tenant.NewRegistry(t.TempDir())
	_, key, err := registry.Create("one")
	if err != nil {
		t.Fatal(err)
	}
	mayUse, err := tenant.DeriveKey([]byte(strings.Repeat("k", 32)), "of a tenant", "two")
	if err != nil {
		t.Fatal(err)
	}
	const ofNobody = tenant.KeyPrefix + "00000000000000000000000000000000"
	if _, err := registry.EnsureExternal("two", "two", mayUse, []tenant.Capability{tenant.CapabilityUse}); err != nil {
		t.Fatal(err)
	}
	multi := &MultiTenant{Base: base, Registry: registry, StackTenantKeySecret: []byte(strings.Repeat("k", 32)), StackTenantDeleteToken: []byte(testStackTenantDeleteToken),
		StackVerifier: fakeStackVerifier{claims: stackauth.Claims{ProjectID: "project", SelectedTeamID: "t", Email: "user@example.com"}}}
	doors := map[string]http.Handler{"private": multi.Handler(base.Handler()), "public": base.PublicHandler()}
	table("a server of tenants", doors, "TALURIXCDHWYSOKBNEF", 11, slices.Concat(callers[:1], callers[10:13], []testCaller{
		{name: "a tenant's key", header: bearer(key)},
		{name: "a tenant's key as a key", header: in("X-Api-Key", key)},
		{name: "a key that may use alone", header: bearer(mayUse)},
		{name: "a key of no tenant", header: bearer(ofNobody)},
		{name: "a login at Stack", header: bearer("stack-access")},
		{name: "a login at Stack with the operator's tokens", header: map[string]string{"Authorization": "Bearer stack-access",
			"X-Subrouter-Tenant-Delete-Token": testStackTenantDeleteToken, "X-Subrouter-Stack-Control-Token": testStackTenantDeleteToken}},
		{name: "a tenant's key in the path", under: "/t/" + key},
		{name: "in the path, a key that may use alone", under: "/t/" + mayUse},
		{name: "in the path, a key of no tenant", under: "/t/" + ofNobody},
	}), base.Lifecycle)
	return strings.TrimRight(out.String(), "\n") + "\n"
}

// tailnetOf is a tailscaled that knows one machine, and how often it was asked.
type tailnetOf struct {
	address string
	asked   *int
}

func (one tailnetOf) Authorize(_ context.Context, remoteAddr string) (tailnet.Identity, bool) {
	if one.asked != nil {
		*one.asked++
	}
	return tailnet.Identity{}, remoteAddr == one.address
}

// Who a caller is on the tailnet costs a question to tailscaled. A turn never needs the answer, and a command only when nothing
// else lets it in.
func TestATurnAsksTailscaleNothing(t *testing.T) {
	server, tokens := membershipPoolServer(t, okUpstream(t))
	asked := 0
	server.TailnetAuth = tailnetOf{"100.64.0.9:50000", &asked}
	handler := server.Handler()
	for _, c := range []struct {
		asks, granted string
		token         string
		want          int
	}{{"T", "t", tokens.membership, 0}, {"T", "T", tokens.admin, 0}, {"T", "401:T", "", 0}, {"A", "A", tokens.admin, 0}, {"A", "A", "", 1}} {
		asked = 0
		if got := askDoors(handler, c.asks, "", "100.64.0.9:50000", "100.64.0.1:31415", "100.64.0.1:31415", bearer(c.token)); got != c.granted || asked != c.want {
			t.Errorf("%s with %q: %s and %d questions, want %s and %d", c.asks, c.token, got, asked, c.granted, c.want)
		}
	}
}

// Whoever runs a server of tenants may have set the same secret for its three shared tokens. Then it does what each of them does.
func TestOneSecretForAllSharedTokensDoesWhatEachDoes(t *testing.T) {
	server, _ := membershipPoolServer(t, okUpstream(t))
	server.LocalProxyToken, server.AdminToken, server.AccountImportToken = "one-secret", "one-secret", "one-secret"
	const from, to = "100.64.0.9:50000", "100.64.0.1:31415"
	if got := askDoors(server.Handler(), "TAIX", "", from, to, to, bearer("one-secret")); got != "TAIX" {
		t.Errorf("it is granted %s, want a turn, the pages, and logins in and out", got)
	}
}

// onTailnetForTest says whether this machine's Tailscale is up.
func onTailnetForTest(t *testing.T, up bool) {
	t.Helper()
	was := thisHost
	thisHost = &hostTailnet{interfaces: func() ([]net.Addr, error) {
		if !up {
			return nil, nil
		}
		return []net.Addr{&net.IPNet{IP: net.ParseIP("fd7a:115c:a1e0::1"), Mask: net.CIDRMask(128, 128)}}, nil
	}}
	t.Cleanup(func() { thisHost = was })
}

// Other VPNs and mobile networks give out 100.64.0.0/10 too, and who may administer hangs on it.
func TestOnlyATailscaleInterfaceIsTheTailnet(t *testing.T) {
	for name, c := range map[string]struct {
		has  []string
		want bool
	}{
		"a Tailscale IPv6 address beside another one": {[]string{"203.0.113.20/24", "fd7a:115c:a1e0::9/128"}, true},
		"a 100.64.0.0/10 address alone":               {[]string{"203.0.113.20/24", "100.64.0.7/32"}, false},
		"an fd7a address that is not Tailscale's":     {[]string{"fd7a:115c:a1e1::7/128"}, false},
	} {
		host := &hostTailnet{interfaces: func() (all []net.Addr, err error) {
			for _, cidr := range c.has {
				ip, network, err := net.ParseCIDR(cidr)
				if err != nil {
					t.Fatal(err)
				}
				all = append(all, &net.IPNet{IP: ip, Mask: network.Mask})
			}
			return all, nil
		}}
		if got := host.onTailnet(); got != c.want {
			t.Errorf("%s: on the tailnet %v, want %v", name, got, c.want)
		}
	}
}

// Each write to a box asks whether this machine is on the tailnet. That must not cost a look at all interfaces for each piece of
// an upload, and one look that fails must not cut the turns that run.
func TestTheTailnetIsLookedAtNowAndThen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		looks, unreadable := 0, false
		host := &hostTailnet{interfaces: func() ([]net.Addr, error) {
			if looks++; unreadable {
				return nil, errors.New("busy")
			}
			return []net.Addr{&net.IPNet{IP: net.ParseIP("fd7a:115c:a1e0::1"), Mask: net.CIDRMask(128, 128)}}, nil
		}}
		for range 1000 {
			host.onTailnet()
		}
		if looks != 1 {
			t.Errorf("a thousand writes at once looked %d times", looks)
		}
		unreadable = true
		time.Sleep(time.Minute)
		if !host.onTailnet() || looks != 2 {
			t.Errorf("after a look that failed: on the tailnet %v, %d looks", host.onTailnet(), looks)
		}
	})
}

// With no proxy token set, a turn from this machine is served and one from any other machine is refused: until 2026-12-23 an
// empty token opened the pool to every host that reached the port, as on 2026-08-13.
func TestWithoutAProxyTokenOnlyThisMachineIsServed(t *testing.T) {
	private := Server{}
	allowed, tenant, withToken := Server{AllowUnauthenticatedProxy: true}, Server{tenantControlAuthorized: true}, Server{LocalProxyToken: "set"}
	for _, c := range []struct {
		name   string
		server Server
		from   string
		want   bool
	}{
		{"loopback", private, "127.0.0.1:5555", true},
		{"loopback, IPv6", private, "[::1]:5555", true},
		{"a Unix socket on Linux", private, "@", true},
		{"a Unix socket on a Mac", private, "", true},
		{"the tailnet", private, "100.64.0.9:5555", false},
		{"the local network", private, "192.168.1.9:5555", false},
		{"an address that cannot be read", private, "somewhere", false},
		{"the tailnet, with --allow-unauthenticated-proxy", allowed, "100.64.0.9:5555", true},
		{"the public address, with --allow-unauthenticated-proxy", allowed.publicSurfaceServer(), "198.51.100.7:5555", false},
		{"the public address, from this machine", private.publicSurfaceServer(), "127.0.0.1:5555", false},
		{"a tenant, whose key the path carried", tenant, "198.51.100.7:5555", true},
		{"loopback, with a token set", withToken, "127.0.0.1:5555", false},
	} {
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:31415/v1/messages", nil)
		r.RemoteAddr = c.from
		// A header is no place: whoever stands elsewhere can write one.
		r.Header.Set("X-Forwarded-For", "127.0.0.1")
		r.Header.Set("X-Real-IP", "127.0.0.1")
		if got := c.server.localProxyAuthorized(r); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// A lease that an administrator gave a sandbox opens turns from wherever the sandbox stands on the private address. One that is
// made up opens nothing, in any of the ways to show one, nor does a real one at the public address.
func TestOnlyARealLeaseIsAToken(t *testing.T) {
	server := Server{
		Accounts: []accounts.Account{{ID: "oauth@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "t", AccountID: "a"}},
		Sessions: newSessionStore(t), Scheduler: selectacct.NewScheduler(nil), AdminToken: "service-admin-token", MaxBodyBytes: 1024,
	}.normalized()
	lease, _ := issueSessionLease(t, server.Handler(), "codex", "openai/gpt-5.4")
	real := lease.Environment["CLOUDMUX_SUBROUTER_LEASE_TOKEN"]
	forged := real[:len(real)-4] + "AAAA"
	if !looksLikeSessionLeaseToken(forged) {
		t.Fatal("the forged lease does not look like one, and the test proves nothing")
	}
	for _, c := range []struct {
		name, header, value string
		server              Server
		want                bool
	}{
		{"a real one", "Authorization", "Bearer " + real, server, true},
		{"a real one at the public address", "Authorization", "Bearer " + real, server.publicSurfaceServer(), false},
		{"a forged one", "Authorization", "Bearer " + forged, server, false},
		{"a forged one as a key", "X-Api-Key", forged, server, false},
		{"a word in the header for leases", "X-Subrouter-Lease", "anything", server, false},
	} {
		r := httptest.NewRequest(http.MethodPost, "http://100.64.0.1:31415/v1/responses", nil)
		r.RemoteAddr = "100.64.0.9:5555"
		r.Header.Set(c.header, c.value)
		if got := c.server.localProxyAuthorized(r); got != c.want {
			t.Errorf("%s, from another machine: %v, want %v", c.name, got, c.want)
		}
	}
}

// The token of config.json is asked of callers on this machine and taken from them alone: at any other place it is no
// credential, and administration never takes it.
func TestTheMachinesOwnTokenCountsOnThisMachineAlone(t *testing.T) {
	onTailnetForTest(t, true)
	server, _ := namedTokenServer(t)
	const token = "the-machines-token"
	server.LocalProxyToken = ""
	server.MachineTokens = func() (bool, []string) { return true, []string{token} }
	for _, c := range []struct {
		name, from string
		server     Server
		token      string
		want       bool
	}{
		{"here with it", "127.0.0.1:5555", server, "the-machines-token", true},
		{"here on a socket", "@", server, "the-machines-token", true},
		{"here without it", "127.0.0.1:5555", server, "", false},
		{"here with another", "127.0.0.1:5555", server, "the-machines-toke", false},
		{"the tailnet", "100.64.0.9:5555", server, "the-machines-token", false},
		{"the local network", "192.168.1.9:5555", server, "the-machines-token", false},
		{"the public address", "198.51.100.7:5555", server.publicSurfaceServer(), "the-machines-token", false},
		{"the public address, from this machine", "127.0.0.1:5555", server.publicSurfaceServer(), "the-machines-token", false},
	} {
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:31415/v1/messages", nil)
		r.RemoteAddr = c.from
		r.Header.Set("Authorization", "Bearer "+c.token)
		if got := c.server.localProxyAuthorized(r); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
		if c.server.pageCaller(r).admin {
			t.Errorf("%s: administration takes it", c.name)
		}
	}
	// The file changed since the daemon started. Each token that it named meanwhile is taken here until the next worker, and while
	// none is asked every caller here is served. A caller elsewhere gets in with none of them.
	for _, asked := range []bool{true, false} {
		server.MachineTokens = func() (bool, []string) { return asked, []string{"first", "second", "third"} }
		for token, want := range map[string]bool{"first": true, "second": true, "third": true, "fourth": !asked, "": !asked} {
			r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:31415/v1/messages", nil)
			r.Header.Set("Authorization", "Bearer "+token)
			r.RemoteAddr = "127.0.0.1:5555"
			if got := server.localProxyAuthorized(r); got != want {
				t.Errorf("a token is asked: %v; here with %q: %v, want %v", asked, token, got, want)
			}
			r.RemoteAddr = "100.64.0.9:5555"
			if server.localProxyAuthorized(r) {
				t.Errorf("a token is asked: %v; over the tailnet %q gets in", asked, token)
			}
		}
	}
}

// control.sock asks for no token, whatever tokens the daemon knows, and takes every command. It takes no turn, no path that would
// go to a provider, and nothing that a web page sends. The private address is as it was: a caller without a token who is not here
// gets nothing by naming the same route.
func TestControlSockTakesCommandsAndNoTurns(t *testing.T) {
	names, pools, secrets := callerPools(t)
	ask := func(handler http.Handler, method, path string, header ...string) int {
		r := httptest.NewRequest(method, "http://anything"+path, strings.NewReader("{}"))
		r.RemoteAddr = "control.sock uid=0 pid=7"
		for i := 0; i+1 < len(header); i += 2 {
			r.Header.Set(header[i], header[i+1])
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Code
	}
	for _, name := range names {
		server := pools[name]
		server.Boxes = func() []config.Box { t.Errorf("%s: a box was looked up", name); return nil }
		control, private := server.ControlHandler(), server.Handler()
		// No command is passed on from an address.
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			public := server.PublicHandler()
			for where, handler := range map[string]http.Handler{"private": private, "public": public} {
				path := AtPath + "one/_subrouter/accounts"
				r := httptest.NewRequest(method, "http://127.0.0.1:31415"+path, nil)
				r.RemoteAddr = "127.0.0.1:5555"
				r.Header.Set("Authorization", "Bearer "+secrets["live admin"])
				w := httptest.NewRecorder()
				if handler.ServeHTTP(w, r); w.Code/100 == 2 {
					t.Errorf("%s: %s of %s at the %s address answers %d", name, method, path, where, w.Code)
				}
			}
		}
		for _, route := range pools[name].normalized().routeTable() {
			if !strings.HasPrefix(route.pattern, "/_subrouter/") || strings.HasSuffix(route.pattern, "/") || route.public && !route.publicAdmin {
				continue // turns, folders, and what has a gate of its own
			}
			for _, method := range []string{http.MethodGet, http.MethodDelete} {
				if code := ask(control, method, route.pattern); code == http.StatusUnauthorized || code == http.StatusForbidden {
					t.Errorf("%s: %s %s over control.sock answers %d", name, method, route.pattern, code)
				}
			}
			if name == "rows alone, a box after the import" && route.pattern != "/_subrouter/stream-stats" {
				for _, shown := range []string{"nothing", "live peer", "live membership"} {
					if shown == "live peer" && (route.pattern == "/_subrouter/usage-status" || route.pattern == AccountLedgerPath) {
						continue // what a box may read of another
					}
					if code := ask(private, http.MethodGet, route.pattern, "Authorization", "Bearer "+secrets[shown]); code != http.StatusUnauthorized && code != http.StatusForbidden {
						t.Errorf("%s at the private address, from elsewhere, answers %d to %s", route.pattern, code, shown)
					}
				}
			}
		}
		for _, path := range []string{"/", "/v1/messages", "/v1/responses", "/backend-api/codex/responses", "/t/key/v1/messages", "/bedrock/model/x/invoke"} {
			for _, method := range []string{http.MethodPost, http.MethodHead} {
				if code := ask(control, method, path, "Authorization", "Bearer "+secrets["live peer"]); code != http.StatusNotFound {
					t.Errorf("%s: a turn over control.sock, %s %s, answers %d, want 404", name, method, path, code)
				}
			}
		}
		if code := ask(control, http.MethodGet, "/_subrouter/sessions", "Origin", "https://evil.example"); code != http.StatusForbidden {
			t.Errorf("%s: a web page's request over control.sock answers %d", name, code)
		}
	}
}

// Once an administrator's token was made, administration needs one for good: revoked, run out, gone from the file or
// unreadable, it never falls back to "anybody" while the daemon runs.
func TestAdministrationStaysClosedOnceThereWasAnAdministrator(t *testing.T) {
	store := accesstoken.Store{Path: accesstoken.PathIn(t.TempDir())}
	server := Server{AccessTokens: accesstoken.NewChecker(store.Path, nil)}
	asked := httptest.NewRequest(http.MethodGet, "http://100.64.0.1:31415/_subrouter/sessions", nil)
	asked.RemoteAddr = "100.64.0.9:5555"
	open := func() bool { return server.authorizeAdmin(asked.Clone(t.Context())) }
	if !open() || server.AuthMode(asked) != "open" {
		t.Fatal("a daemon that never had an administrator's token refused a caller of its private address (owner decision 8)")
	}
	if _, _, err := store.Mint("client", accesstoken.RoleMembership, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if !open() {
		t.Fatal("a client's token closed administration")
	}
	secret, _, err := store.Mint("owner", accesstoken.RoleAdmin, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if open() || server.AuthMode(asked) != "token" {
		t.Fatalf("with an administrator's token made: open %v, mode %q", open(), server.AuthMode(asked))
	}
	r := httptest.NewRequest(http.MethodGet, "http://100.64.0.1:31415/_subrouter/sessions", nil)
	r.RemoteAddr = "100.64.0.9:5555"
	r.Header.Set("Authorization", "Bearer "+secret)
	if !server.authorizeAdmin(r) {
		t.Fatal("the administrator's own token was refused")
	}
	if _, err := store.Revoke("owner"); err != nil {
		t.Fatal(err)
	}
	if open() {
		t.Fatal("a revoked administrator's token opened administration")
	}
	for name, spoil := range map[string]func() error{
		"a file that is gone":        func() error { return os.Remove(store.Path) },
		"a file that does not parse": func() error { return os.WriteFile(store.Path, []byte("{"), 0o600) },
		"an empty list":              func() error { return os.WriteFile(store.Path, []byte(`{"version":1,"tokens":[]}`), 0o600) },
	} {
		if err := spoil(); err != nil {
			t.Fatal(err)
		}
		if open() {
			t.Errorf("%s opened administration", name)
		}
	}
	// Another process never saw the row. Without the file it cannot know, and unreadable it must assume one.
	if err := os.WriteFile(store.Path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	server.AccessTokens = accesstoken.NewChecker(store.Path, nil)
	if open() {
		t.Error("a new process opened administration on a token file that it cannot read")
	}
}

// While public_admin is off, a named administrator's token is taken at the public port over the tailnet and nowhere else, and
// it never pays for a turn there.
func TestAnAdministratorOverTheTailnetNeedsNoPublicAdmin(t *testing.T) {
	server, tokens := namedTokenServer(t)
	public := server.PublicHandler()
	ask := func(method, path, from, to, token string) int {
		r := httptest.NewRequest(method, "https://"+to+path, nil)
		r.RemoteAddr = from
		local, err := net.ResolveTCPAddr("tcp", to)
		if err != nil {
			t.Fatal(err)
		}
		r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, net.Addr(local)))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		public.ServeHTTP(w, r)
		return w.Code
	}
	const near, box, far, outside = "100.64.0.9:5555", "100.64.0.1:31416", "198.51.100.7:5555", "203.0.113.5:31416"
	onTailnetForTest(t, true)
	for _, c := range []struct {
		name, method, path, from, to, token string
		want                                int
	}{
		{"an admin route", "GET", "/_subrouter/sessions", near, box, tokens.admin, 200},
		{"an admin route, IPv6", "GET", "/_subrouter/sessions", "[fd7a:115c:a1e0::9]:5555", "[fd7a:115c:a1e0::1]:31416", tokens.admin, 200},
		{"the usage page", "GET", "/_subrouter/usage-status", near, box, tokens.admin, 200},
		{"a turn", "HEAD", "/", near, box, tokens.admin, 401},
		{"an admin route that is never public", "GET", "/_subrouter/token-usage", near, box, tokens.admin, 404},
		{"the shared token", "GET", "/_subrouter/sessions", near, box, "admin-token", 404},
		{"a peer's token", "GET", "/_subrouter/sessions", near, box, tokens.peer, 404},
		{"from the internet", "GET", "/_subrouter/sessions", far, outside, tokens.admin, 404},
		{"a tailnet source at the outside address", "GET", "/_subrouter/sessions", near, outside, tokens.admin, 404},
		{"an outside source at the tailnet address", "GET", "/_subrouter/sessions", far, box, tokens.admin, 404},
		{"a relay on the box itself, which may bring anybody", "GET", "/_subrouter/sessions", "100.64.0.1:5555", box, tokens.admin, 404},
		{"the usage page from the internet", "GET", "/_subrouter/usage-status", far, outside, tokens.admin, 401},
	} {
		if got := ask(c.method, c.path, c.from, c.to, c.token); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
	onTailnetForTest(t, false)
	if got := ask("GET", "/_subrouter/sessions", near, box, tokens.admin); got != 404 {
		t.Errorf("with Tailscale down an address of its range got %d, want 404", got)
	}
}

// requestFromHere is a request as a caller on this machine makes it. One of httptest comes from a machine elsewhere, whose turns
// need a token.
func requestFromHere(method, target string, body io.Reader) *http.Request {
	r := httptest.NewRequest(method, target, body)
	r.RemoteAddr, r.Host = "127.0.0.1:50000", "127.0.0.1:31415"
	return r
}

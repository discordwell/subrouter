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
	keeps := func(rows ...accesstoken.Token) *accesstoken.Checker {
		file := accesstoken.Store{Path: accesstoken.PathIn(t.TempDir())}
		if err := file.Keep(rows); err != nil {
			t.Fatal(err)
		}
		return accesstoken.NewChecker(file.Path, nil)
	}
	later := time.Now().Add(time.Hour)
	importer := accesstoken.Store{}.Shared("import", accesstoken.RoleImport, secrets["import"], later)
	taken := base(keeps(importer, accesstoken.Store{}.Shared("proxy", accesstoken.RoleMembership, secrets["shared proxy"], later),
		accesstoken.Store{}.Shared("admin", accesstoken.RoleAdmin, secrets["shared admin"], later)))
	taken.PublicAdmin = true
	add("shared tokens taken over as rows, public_admin on", taken)
	add("an import token taken over as a row, alone", base(keeps(importer)))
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
			answer := func(method, path, present string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, "http://"+stand.host+path, nil)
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
				return w
			}
			// Upstream's sr reads there whether it can bring in a login. It once said no where sr add worked.
			says, takes := strings.Contains(answer("GET", "/_subrouter/health", "nothing").Body.String(), `"account_import": "enabled"`), false
			for _, present := range presents {
				granted := ""
				for _, ask := range callerAsks {
					w := answer(ask.method, ask.path, present)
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
				takes = takes || strings.Contains(granted, "I")
				if granted == "" {
					granted = "-"
				}
				fmt.Fprintf(&got, " %s=%s", strings.ReplaceAll(present, " ", "_"), granted)
			}
			if says != takes {
				t.Errorf("%s, %s: the health page says that a login can be brought in: %v, and somebody can: %v", name, stand.name, says, takes)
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
	// Each line with where it stands, so that one more or one less makes no other look changed.
	placed := func(text string) (all []string) {
		section, place := "", ""
		for line := range strings.SplitSeq(text, "\n") {
			if strings.HasPrefix(line, "==") {
				section, place = line, ""
			} else if !strings.HasPrefix(line, " ") {
				place = line
			}
			all = append(all, section+"\n "+place+"\n "+line)
		}
		return all
	}
	before, now := placed(string(want)), placed(got.String())
	for _, line := range before {
		if !slices.Contains(now, line) {
			t.Errorf("it is not so any more: %s", line)
		}
	}
	for _, line := range now {
		if !slices.Contains(before, line) {
			t.Errorf("it is so now: %s", line)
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

// Callers that testdata/callers.txt does not have: at places that only some systems have, with what only looks like a token, and where
// a setting has changed since the daemon started. Until 2026-12-23 an empty token opened the pool to every host that reached the port.
func TestCallersThatTheTableDoesNotHave(t *testing.T) {
	const near, box, boxOutside, far = "100.64.0.9:5555", "100.64.0.1:31416", "203.0.113.5:31416", "198.51.100.7:5555"
	bare := Server{Upstream: okUpstream(t), Sessions: newSessionStore(t), Scheduler: selectacct.NewScheduler(nil), MaxBodyBytes: 1024, Accounts: []accounts.Account{login("ann@example.com", accounts.ProviderCodex)}}
	named, tokens := membershipPoolServer(t, bare.Upstream)
	one, asking, silent := named, bare, bare
	one.LocalProxyToken, one.AdminToken, one.AccountImportToken = "one-secret", "one-secret", "one-secret"
	inFile := []string{"first", "second", "third"} // each that config.json has named since the start
	asking.MachineTokens = func() (bool, []string) { return true, inFile }
	silent.MachineTokens = func() (bool, []string) { return false, inFile }
	leasing := leases(t, bare, bare.Accounts...).normalized()
	lease, _ := issueSessionLease(t, leasing.Handler(), "codex", "gpt-5.4")
	made := tokenOf(lease)[:len(tokenOf(lease))-4] + "AAAA"
	for _, row := range []struct {
		name           string
		handler        http.Handler
		asks, from, to string
		header         map[string]string
		granted        string
	}{
		{"a program on the socket of a Mac", bare.Handler(), "T", "", "", nil, "T"},
		{"a program here, by IPv6", bare.Handler(), "T", "[::1]:5555", "", nil, "T"},
		{"a program here, by a relay that says so", bare.Handler(), "T", "127.0.0.1:5555", "", map[string]string{"X-Forwarded-For": "127.0.0.1"}, "T"},
		{"an address that cannot be read", bare.Handler(), "T", "somewhere", "", nil, "401:T"},
		{"another machine that says that it is here", bare.Handler(), "T", near, box, map[string]string{"X-Forwarded-For": "127.0.0.1", "X-Real-IP": "127.0.0.1"}, "401:T"},
		{"a lease", leasing.Handler(), "T", near, box, bearer(tokenOf(lease)), "T"},
		{"a lease that somebody made up", leasing.Handler(), "T", near, box, bearer(made), "401:T"},
		{"one that is shown as a key", leasing.Handler(), "T", near, box, map[string]string{"X-Api-Key": made}, "401:T"},
		{"a word in the place of a lease", leasing.Handler(), "T", near, box, map[string]string{"X-Subrouter-Lease": "anything"}, "401:T"},
		{"one secret in the place of three", one.Handler(), "TAIX", near, box, bearer("one-secret"), "TAIX"},
		{"a token that config.json names since", asking.Handler(), "T", "127.0.0.1:5555", "", bearer("third"), "T"},
		{"a token that it does not name", asking.Handler(), "T", "127.0.0.1:5555", "", bearer("thir"), "401:T"},
		{"a token that it names, from another machine", asking.Handler(), "T", near, box, bearer("third"), "401:T"},
		{"no token, where none is asked", silent.Handler(), "T", "127.0.0.1:5555", "", nil, "T"},
		{"no token, where none is asked, from another machine", silent.Handler(), "T", near, box, nil, "401:T"},
		// An administrator is one at the public port too, but over the tailnet alone, and never pays for a turn there.
		{"an administrator over the tailnet", named.PublicHandler(), "TALU", near, box, bearer(tokens.admin), "AU 401:T 404:L"},
		{"by IPv6", named.PublicHandler(), "TALU", "[fd7a:115c:a1e0::9]:5555", "[fd7a:115c:a1e0::1]:31416", bearer(tokens.admin), "AU 401:T 404:L"},
		{"from outside, at the address of the tailnet", named.PublicHandler(), "TALU", far, box, bearer(tokens.admin), "401:TU 404:AL"},
		{"from the tailnet, at the address for everybody", named.PublicHandler(), "TALU", near, boxOutside, bearer(tokens.admin), "401:TU 404:AL"},
		{"by a relay on the box, which may bring anybody", named.PublicHandler(), "TALU", "100.64.0.1:5555", box, bearer(tokens.admin), "401:TU 404:AL"},
	} {
		onTailnetForTest(t, true)
		if got := askDoors(row.handler, row.asks, "", row.from, row.to, "127.0.0.1:31415", row.header); got != row.granted {
			t.Errorf("%s: %s, want %s", row.name, got, row.granted)
		}
	}
	onTailnetForTest(t, false)
	if got := askDoors(named.PublicHandler(), "A", "", near, box, box, bearer(tokens.admin)); got != "404:A" {
		t.Errorf("an administrator over the tailnet while Tailscale is down: %s", got)
	}
}

// control.sock takes every command without a token, also one that is added later, but no turn and no path that would go to a provider.
// None of those commands opens at the private address to a stranger, a box or a client, but for what a box may read of another.
func TestControlSockTakesCommandsAndNoTurns(t *testing.T) {
	server, tokens := membershipPoolServer(t, okUpstream(t))
	server.Boxes = func() []config.Box { t.Error("a box was looked up"); return nil }
	control, private := server.ControlHandler(), server.Handler()
	const socket, elsewhere = "control.sock uid=0 pid=7", "203.0.113.9:5555"
	closed := func(code int) bool { return code == http.StatusUnauthorized || code == http.StatusForbidden }
	for _, route := range server.normalized().routeTable() {
		if !strings.HasPrefix(route.pattern, "/_subrouter/") || strings.HasSuffix(route.pattern, "/") || route.public && !route.publicAdmin {
			continue // turns, folders, and what has a gate of its own
		}
		for _, method := range []string{http.MethodGet, http.MethodDelete} {
			if code := serveCode(control, method, route.pattern, socket, nil); closed(code) {
				t.Errorf("%s %s over control.sock answers %d", method, route.pattern, code)
			}
		}
		if route.pattern == "/_subrouter/stream-stats" {
			continue
		}
		for who, token := range map[string]string{"nobody": "", "a box": tokens.peer, "a client": tokens.membership} {
			reads := who == "a box" && (route.pattern == "/_subrouter/usage-status" || route.pattern == AccountLedgerPath)
			if code := serveCode(private, http.MethodGet, route.pattern, elsewhere, bearer(token)); closed(code) == reads {
				t.Errorf("%s at the private address answers %d to %s", route.pattern, code, who)
			}
		}
	}
	for _, path := range []string{"/", "/v1/messages", "/v1/responses", "/backend-api/codex/responses", "/t/key/v1/messages", "/bedrock/model/x/invoke"} {
		for _, method := range []string{http.MethodPost, http.MethodHead} {
			if code := serveCode(control, method, path, socket, bearer(tokens.peer)); code != http.StatusNotFound {
				t.Errorf("a turn over control.sock, %s %s, answers %d, want 404", method, path, code)
			}
		}
	}
	if said := roleRequest(control, http.MethodGet, "/_subrouter/health", socket, nil).Body.String(); !strings.Contains(said, `"account_import": "enabled"`) {
		t.Errorf("sr add needs no token over control.sock, and the health page says there %s", said)
	}
	// A command for a box goes to it over control.sock alone, and from no address.
	for where, handler := range map[string]http.Handler{"private": private, "public": server.PublicHandler()} {
		if code := serveCode(handler, http.MethodGet, AtPath+"one/_subrouter/accounts", "127.0.0.1:5555", bearer(tokens.admin)); code/100 == 2 {
			t.Errorf("a command for a box at the %s address answers %d", where, code)
		}
	}
}

// Once an administrator's token was made, administration needs one for good: revoked, run out, gone from the file or unreadable, it
// never falls back to "anybody" while the daemon runs. A revoke counts at the next request, and for that token alone.
func TestAdministrationStaysClosedOnceThereWasAnAdministrator(t *testing.T) {
	store := accesstoken.Store{Path: accesstoken.PathIn(t.TempDir())}
	server := Server{AccessTokens: accesstoken.NewChecker(store.Path, nil), Sessions: newSessionStore(t)}
	open := func(token string) bool {
		return serveCode(server.Handler(), http.MethodGet, "http://100.64.0.1:31415/_subrouter/sessions", "100.64.0.9:5555", bearer(token)) == http.StatusOK
	}
	mint := func(name string, role accesstoken.Role) string {
		t.Helper()
		secret, _, err := store.Mint(name, role, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return secret
	}
	if !open("") {
		t.Fatal("a daemon that never had an administrator's token refused a caller of its private address (owner decision 8)")
	}
	if mint("client", accesstoken.RoleMembership); !open("") {
		t.Fatal("a client's token closed administration")
	}
	owner, other := mint("owner", accesstoken.RoleAdmin), mint("other", accesstoken.RoleAdmin)
	if open("") || !open(owner) || !open(other) {
		t.Fatalf("with two administrators: open to nobody %v, to them %v and %v", open(""), open(owner), open(other))
	}
	if _, err := store.Revoke("owner"); err != nil || open(owner) || !open(other) || open("") {
		t.Fatalf("one is revoked (%v): it opens %v, the other %v, none %v", err, open(owner), open(other), open(""))
	}
	for name, spoil := range map[string]func() error{
		"a file that is gone":        func() error { return os.Remove(store.Path) },
		"a file that does not parse": func() error { return os.WriteFile(store.Path, []byte("{"), 0o600) },
		"an empty list":              func() error { return os.WriteFile(store.Path, []byte(`{"version":1,"tokens":[]}`), 0o600) },
	} {
		if err := spoil(); err != nil {
			t.Fatal(err)
		}
		if open("") {
			t.Errorf("%s opened administration", name)
		}
	}
	// Another process never saw the row. Without the file it cannot know, and unreadable it must assume one.
	if err := os.WriteFile(store.Path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if server.AccessTokens = accesstoken.NewChecker(store.Path, nil); open("") {
		t.Error("a new process opened administration on a token file that it cannot read")
	}
}

// requestFromHere is a request as a caller on this machine makes it. One of httptest comes from a machine elsewhere, whose turns
// need a token.
func requestFromHere(method, target string, body io.Reader) *http.Request {
	r := httptest.NewRequest(method, target, body)
	r.RemoteAddr, r.Host = "127.0.0.1:50000", "127.0.0.1:31415"
	return r
}

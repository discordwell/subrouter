package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/tenant"
)

const testTenantKey = "srt_0123456789abcdef0123456789abcdef"

// The key of a tenant stands in the address, so by plain http it goes to this machine and to a node of the tailnet alone, and there to
// the very address that was looked at. An address of the tailnet's range proves nothing: carriers use that range too.
func TestTenantScopedHTTPAllowsAndPinsSafeAddresses(t *testing.T) {
	names := map[string][]string{"rebinding.example": {"127.0.0.1"}, "localhost": {"::1"}, "M3.Example.TS.Net.": {"100.88.0.9"}, "evil.example": {"100.88.0.9"},
		"funnel.ts.net": {"203.0.113.10"}, "m3.example.ts.net": {"100.88.0.9", "203.0.113.10"}}
	lookup := func(_ context.Context, host string) (found []net.IPAddr, _ error) {
		for _, ip := range names[host] {
			found = append(found, net.IPAddr{IP: net.ParseIP(ip)})
		}
		return found, nil
	}
	load := func(context.Context) ([]byte, error) {
		return []byte(`{"Self":{"ID":"self","Online":true},
			"Peer":{"node-m3":{"ID":"node-m3","DNSName":"m3.example.ts.net.","TailscaleIPs":["100.88.0.9","fd7a:115c:a1e0::1"],"Online":true}}}`), nil
	}
	for from, to := range map[string]string{ // "" is refused
		"https://router.example":         "https://router.example",
		"http://127.0.0.1:31415":         "http://127.0.0.1:31415",
		"http://[::1]:31415":             "http://[::1]:31415",
		"http://rebinding.example:31415": "http://127.0.0.1:31415",
		"http://localhost:31415":         "http://[::1]:31415",
		"http://M3.Example.TS.Net.:314":  "http://100.88.0.9:314",
		"http://100.88.0.9:31415":        "http://100.88.0.9:31415",
		"http://[fd7a:115c:a1e0::1]:314": "http://[fd7a:115c:a1e0::1]:314",
		"http://192.168.1.10:31415":      "",
		"http://100.88.0.10:31415":       "",
		"http://evil.example":            "",
		"http://funnel.ts.net":           "",
		"http://m3.example.ts.net":       "", // one of its two addresses is somebody else's
	} {
		if to != "" {
			to += "/t/" + testTenantKey
		}
		got, err := secureTenantServerURLWithResolvers(t.Context(), from+"/t/"+testTenantKey, srServerConfig{TenantKey: testTenantKey}, lookup, load)
		if got != to || (err == nil) != (to != "") {
			t.Errorf("%s goes to %q, %v; want %q", from, got, err, to)
		}
	}

	// Where a name has both kinds of address, the daemon may listen on one of them.
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	names["localhost"] = []string{"::1", "127.0.0.1"}
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	if got, err := secureTenantServerURLWithResolvers(t.Context(), "http://localhost:"+port+"/t/"+testTenantKey, srServerConfig{TenantKey: testTenantKey}, lookup, nil); got != "http://127.0.0.1:"+port+"/t/"+testTenantKey {
		t.Errorf("localhost goes to %q, %v, and nobody listens there", got, err)
	}
}

// Codex, Claude Code and the commands each build their address from the one that a person gave, whatever that ends in.
func TestTenantScopedBaseURLs(t *testing.T) {
	for _, c := range []struct{ url, key, root string }{
		{"https://router.example", testTenantKey, "https://router.example/t/" + testTenantKey},
		{"https://router.example/v1", testTenantKey, "https://router.example/t/" + testTenantKey},
		{"https://router.example/backend-api", testTenantKey, "https://router.example/t/" + testTenantKey},
		{"http://100.64.0.1:31415", "", "http://100.64.0.1:31415"},
		{"http://192.168.1.10:31415", testTenantKey, ""},
		{"http://192.168.1.10:31415/t/" + testTenantKey, "", ""},
	} {
		server := srServerConfig{Name: "hosted", URL: c.url, TenantKey: c.key}
		codex, codexErr := codexBaseURLForServer(server)
		control, controlErr := serverControlBaseURL(t.Context(), server)
		if control != c.root || strings.TrimSuffix(codex, "/v1") != c.root || (codexErr == nil) != (c.root != "") || (controlErr == nil) != (c.root != "") {
			t.Errorf("%s: Codex goes to %q, %v, and commands to %q, %v; want %q", c.url, codex, codexErr, control, controlErr, c.root)
		}
	}
}

func TestSRTenantLocalCreateListRevoke(t *testing.T) {
	stateDir := filepath.Join(sandboxHostConfig(t), "state")
	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := (srRunner{store: accounts.CodexStore{Dir: filepath.Join(stateDir, "codex", "accounts")}, out: &out, errOut: &out}).run(t.Context(), append([]string{"tenant"}, args...)); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	_, after, _ := strings.Cut(run("create", "acme", "--server", "local"), "srt_")
	if len(after) < 32 || !strings.Contains(run("list"), "acme") {
		t.Fatalf("the key of a new tenant is shown once: %q, and it is on the list:\n%s", after, run("list"))
	}
	key := "srt_" + after[:32]
	registry := tenant.NewRegistry(stateDir)
	if _, _, good, err := registry.ResolveCredential(key); !good || err != nil {
		t.Fatalf("the daemon does not know the key that was shown: %v", err)
	}
	all, _ := registry.List()
	run("key", "revoke", "acme", all[0].Keys[0].Prefix)
	if _, _, good, _ := registry.ResolveCredential(key); good {
		t.Error("the daemon still takes a key that was revoked")
	}
}

// A box has these routes at its private address alone, and a command comes to its public one.
func TestTenantsAndCreditsAreForTheBoxItself(t *testing.T) {
	m := newGrammarMachine(t, "home")
	for _, args := range [][]string{{"tenant", "list"}, {"tenant", "create", "acme", "--server", "home"}, {"tenant", "key", "create", "acme"}, {"key-credit"}, {"key-credit", "set", "main", "--amount", "5"}} {
		if out, err := m.run("sr", args...); err == nil || !strings.Contains(err.Error(), "nothing was sent") {
			t.Errorf("sr %v: %v\n%s", args, err, out)
		}
	}
	m.requireBoxUntouched("home", "")
}

// A profile that went to a tenant's server and goes elsewhere now does not take the key along.
func TestWriteClaudeProxyEnvClearsStaleTenantKey(t *testing.T) {
	dir := t.TempDir()
	for _, to := range []struct{ url, key string }{{"https://host.example/t/" + testTenantKey, testTenantKey}, {"http://host:31415", ""}} {
		if err := writeClaudeProxyEnv(dir, to.url, to.key); err != nil {
			t.Fatal(err)
		}
		body, _ := os.ReadFile(filepath.Join(dir, "settings.json"))
		if !strings.Contains(string(body), to.url+`"`) || strings.Contains(string(body), `"`+testTenantKey+`"`) != (to.key != "") {
			t.Errorf("for %s Claude Code reads\n%s", to.url, body)
		}
	}
}

// Somebody with a tenant's key works on the shared server alone: no daemon runs here, and what they start and ask goes to their
// place there, until they say local.
func TestATenantWorksOnTheSharedServer(t *testing.T) {
	settingsHome(t)
	here := healthServer(t, http.StatusOK).URL
	launchTargetEnv(t, deadServerURL)
	var asked []string
	shared := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		asked = append(asked, req.Method+" "+strings.TrimPrefix(req.URL.Path, "/t/"+testTenantKey+"/_subrouter/"))
		_ = json.NewEncoder(w).Encode([]proxy.AccountUsageStatus{{AccountStatus: proxy.AccountStatus{ID: "one", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Email: "guest@example.com", AuthValid: true}}})
	}))
	defer shared.Close()
	recorded := writeRecordingClaudeCLI(t)
	sr := func(line string) (string, error) {
		var out strings.Builder
		err := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: &out, errOut: &out}.run(t.Context(), strings.Fields(line))
		return out.String(), err
	}
	for _, line := range []string{"server add guests --url " + shared.URL + " --tenant-key " + testTenantKey, "server use guests"} {
		if said, err := sr(line); err != nil || strings.Contains(said, testTenantKey) {
			t.Fatalf("sr %s: %v\n%s", line, err, said)
		}
	}
	place := shared.URL + "/t/" + testTenantKey
	if address, own, err := codexTarget(io.Discard); address != place+"/v1" || own || err != nil {
		t.Errorf("sr codex goes to %s (own %v), %v", address, own, err)
	}
	if said, err := sr("claude -p hi"); err != nil {
		t.Fatalf("sr claude: %v\n%s", err, said)
	}
	if _, env := readRecordedLaunchSettings(t, filepath.Join(recorded, "settings.json")); env["ANTHROPIC_BASE_URL"] != place {
		t.Errorf("sr claude goes to %v", env["ANTHROPIC_BASE_URL"])
	}
	for line, pages := range map[string]string{"status": "GET usage-status", "list": "GET accounts", "remove guest@example.com": "GET accounts, DELETE accounts/one"} {
		asked = nil
		if said, err := sr(line); err != nil || !strings.Contains(said, "guest@example.com") || strings.Join(asked, ", ") != pages {
			t.Errorf("sr %s asked for %q: %v\n%s", line, asked, err, said)
		}
	}
	if said, err := sr("server use local"); err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	launchTargetEnv(t, here)
	if address, own, err := codexTarget(io.Discard); !sameEndpoint(address, here) || !own {
		t.Errorf("after local sr codex goes to %s (own %v), %v", address, own, err)
	}
}

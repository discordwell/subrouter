package main

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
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
	_, after, _ := strings.Cut(run("create", "acme"), "srt_")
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

package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The first-party socket recipe works only in a launch's process environment
// (PATCHES §30). Written into Claude Code's settings.json, its base URL is
// honoured and its socket is not, and every prompt went to api.anthropic.com:80
// as cleartext HTTP, outside the pool (measured 2026-09-28). `sr doctor` said
// nothing about it, and setup marked a routed file carrying the socket key
// "done" (PATCHES §36).

const testClaudeSocketPath = "/Users/someone/.subrouter/claude.sock"

func writeClaudeSettingsForTest(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Through the doctor itself, on the file setup writes (CLAUDE_CONFIG_DIR).
func TestDoctorFailsWhenClaudeSettingsHoldTheSocketRecipe(t *testing.T) {
	isolateCloudConfig(t)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", healthServer(t, http.StatusOK).URL+"/v1")
	path := filepath.Join(t.TempDir(), "settings.json")
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Dir(path))
	t.Setenv(tailscaleBinaryEnv, filepath.Join(t.TempDir(), "no-tailscale")) // never the host's own
	for env, want := range map[string]string{
		`"ANTHROPIC_BASE_URL":"http://api.anthropic.com","ANTHROPIC_UNIX_SOCKET":"` + testClaudeSocketPath + `"`: "FAIL  Claude settings",
		`"ANTHROPIC_BASE_URL":"` + codexProxyRootURL(localBaseURL()) + `","ANTHROPIC_AUTH_TOKEN":"subrouter"`:    "ok    Claude settings",
	} {
		writeClaudeSettingsForTest(t, path, `{"env":{`+env+`}}`)
		var out bytes.Buffer
		err := runDoctorWith(context.Background(), &fakeController{present: true}, nil, emptyStore(t), &out)
		if got := out.String(); !strings.Contains(got, want) || !strings.Contains(got, path) || strings.HasPrefix(want, "FAIL") && err == nil {
			t.Fatalf("doctor (%v) over %s, want %q:\n%s", err, env, want, got)
		}
	}
}

// §36.4: the doctor judges the settings.json base URL by the transport rule
// every sr server URL answers to (sr_server_transport.go): HTTPS, loopback
// HTTP, or plain HTTP to a Tailscale node online per `tailscale status --json`.
// A tailnet destination that cannot be verified right now warns and says why.
// Everything else plain-http still fails, http://api.anthropic.com first.

// testTailnetOnline is `tailscale status --json` with this machine up and the
// box online at 100.88.0.9.
const testTailnetOnline = `{"Self":{"ID":"self","DNSName":"laptop.tailnet.ts.net.","TailscaleIPs":["100.88.0.2"],"Online":true},` +
	`"Peer":{"node-box":{"ID":"node-box","DNSName":"box.tailnet.ts.net.","TailscaleIPs":["100.88.0.9","fd7a:115c:a1e0::9"],"Online":true}}}`

// The same tailnet with the box down, and with Tailscale stopped here.
const (
	testTailnetBoxOffline = `{"Self":{"ID":"self","DNSName":"laptop.tailnet.ts.net.","TailscaleIPs":["100.88.0.2"],"Online":true},` +
		`"Peer":{"node-box":{"ID":"node-box","DNSName":"box.tailnet.ts.net.","TailscaleIPs":["100.88.0.9"],"Online":false}}}`
	testTailnetStopped = `{"BackendState":"Stopped","Self":{"ID":"self","Online":false},"Peer":{}}`
)

// testTransportLookup answers DNS for the hosts these tests use.
func testTransportLookup(_ context.Context, host string) ([]net.IPAddr, error) {
	answer, ok := map[string]string{
		"box.tailnet.ts.net": "100.88.0.9",
		"api.anthropic.com":  "127.0.0.1", // as a hosts file or a zero-trust client can have it
		"gw.lan.example":     "192.168.1.20",
		"lies.example":       "100.88.0.9", // a tailnet address under a name no node has
		"loopalias":          "127.0.0.1",
	}[strings.TrimSuffix(strings.ToLower(host), ".")]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	return []net.IPAddr{{IP: net.ParseIP(answer)}}, nil
}

// testTailscaleStatus is a status loader; "" is a machine with no Tailscale CLI.
func testTailscaleStatus(status string) tailscaleStatusLoader {
	return func(context.Context) ([]byte, error) {
		if status == "" {
			return nil, errors.New("tailscale CLI not found in PATH or the standard macOS app bundle")
		}
		return []byte(status), nil
	}
}

// The doctor's line about settings.json. A doctor line gets pasted into chats
// and issues, so no password or tenant key may be in it.
func TestClaudeSettingsDoctorCheck(t *testing.T) {
	const root = "http://100.64.0.7:31415" // SUBROUTER_LOCAL_BASE_URL can name one that is not loopback
	const socket = `","ANTHROPIC_UNIX_SOCKET":"` + testClaudeSocketPath
	const nobody = "nobody is asked"
	path := filepath.Join(t.TempDir(), "settings.json")
	for _, tc := range []struct{ base, tailscale, want string }{
		// Loopback, HTTPS and the daemon's own address pass.
		{root, nobody, "ok"},
		{"http://localhost:9999", nobody, "ok"},
		{"https://api.anthropic.com", nobody, "ok"},
		{root + `","ANTHROPIC_UNIX_SOCKET":"`, nobody, "ok"}, // empty is Claude Code's unset
		// The recipe fails whatever this machine resolves its host to, and
		// however it is spelled: Claude Code's URL parser finds the host in all
		// of these.
		{"http://api.anthropic.com" + socket, nobody, "fail"},
		{"http://API.Anthropic.COM.:80", nobody, "fail"},
		{"http:/api.anthropic.com/t/tenant-key-123", nobody, "fail"},
		{root + socket, nobody, "fail"},
		// Plain HTTP passes to a Tailscale node that is online, by its address or
		// its own name, and to nothing else.
		{"http://box.tailnet.ts.net:31415/t/tenant-key-123?key=q-secret", testTailnetOnline, "ok"},
		{"http://100.88.0.9:31415", testTailnetOnline, "ok"},
		{"http://box.tailnet.ts.net:31415" + socket, testTailnetOnline, "fail"},
		{"http://rob:s3cret-pass@box.tailnet.ts.net:31415", testTailnetOnline, "fail"},
		{"http://rob:s3cret-pass@gw.lan.example:8080/t/tenant-key-123", testTailnetOnline, "fail"},
		{"http://100.64.0.77:31415", testTailnetOnline, "fail"}, // carrier-grade NAT, no node of ours
		{"http://lies.example:31415", testTailnetOnline, "fail"},
		{"http://loopalias:31415", nobody, "fail"}, // resolved again on every request
		// One that cannot be verified right now is a warning.
		{"http://100.88.0.9:31415/t/tenant-key-123", "", "warn"},
		{"http://100.88.0.9:31415", testTailnetStopped, "warn"},
		{"http://box.tailnet.ts.net:31415", testTailnetBoxOffline, "warn"},
	} {
		writeClaudeSettingsForTest(t, path, `{"env":{"ANTHROPIC_BASE_URL":"`+tc.base+`"}}`)
		load := testTailscaleStatus(tc.tailscale)
		if tc.tailscale == nobody {
			load = func(context.Context) ([]byte, error) {
				t.Errorf("%s: asked Tailscale", tc.base)
				return nil, errors.New("not expected")
			}
		}
		check := claudeSettingsDoctorCheckWithResolvers(t.Context(), path, root, testTransportLookup, load)
		if check.status != tc.want || !strings.HasPrefix(check.detail, path) {
			t.Errorf("%s: %+v, want %q", tc.base, check, tc.want)
		}
		for _, secret := range []string{"s3cret-pass", "tenant-key-123", "q-secret"} {
			if strings.Contains(check.detail, secret) {
				t.Errorf("%s: the line prints %q: %s", tc.base, secret, check.detail)
			}
		}
	}
	writeClaudeSettingsForTest(t, path, `{"env":{"ANTHROPIC_BASE_URL":"http://api.anthropic.com"}} trailing`)
	if check := claudeSettingsDoctorCheck(t.Context(), path, root); check.status != "warn" {
		t.Errorf("a file that cannot be parsed: %+v, want a warning", check)
	}
	if check := claudeSettingsDoctorCheck(t.Context(), path+".missing", root); check.status != "ok" {
		t.Errorf("no file: %+v, want ok", check)
	}
}

// Setup must not mark a settings.json that names a socket "done", and its
// writer must leave a file the doctor passes -- one that setup then does mark
// done, so the item is not offered forever (PATCHES §36.3).
func TestSetupTakesTheSocketKeyOutOfClaudeSettings(t *testing.T) {
	clearToolSearchEnv(t)
	path := filepath.Join(sandboxHostConfig(t), ".claude", "settings.json")
	root := codexProxyRootURL(localBaseURL())
	for _, base := range []string{root, "http://api.anthropic.com"} {
		writeClaudeSettingsForTest(t, path, `{"env":{"ANTHROPIC_BASE_URL":"`+base+`","ANTHROPIC_AUTH_TOKEN":"subrouter","CLAUDE_CODE_PROMPT_CACHE_TTL":"1h","ANTHROPIC_UNIX_SOCKET":"`+testClaudeSocketPath+`"}}`)
		if _, configured := claudeSettingsForLocal(path, root); configured {
			t.Fatalf("%s: a settings.json naming a socket was marked done", base)
		}
		if _, err := writeClaudeProxyEnvForLocal(); err != nil {
			t.Fatal(err)
		}
		_, configured := claudeSettingsForLocal(path, root)
		if check := claudeSettingsDoctorCheck(t.Context(), path, root); check.status != "ok" || !configured {
			_, _, body := readClaudeSettingsForTest(t, path)
			t.Fatalf("%s: after setup's own write done=%v, and the doctor says %+v:\n%s", base, configured, check, body)
		}
	}
}

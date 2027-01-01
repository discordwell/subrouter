package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	agentkimi "github.com/discordwell/subrouter/internal/agents/kimi"
	"github.com/discordwell/subrouter/internal/proxy"
)

var secretLogin = accounts.StoredCodexAccount{Email: "ann@example.com", Auth: accounts.CodexAuthFile{AuthMode: "chatgpt", OpenAIAPIKey: "sk-access-secret",
	Tokens: &accounts.CodexTokens{AccessToken: "opaque-access", RefreshToken: "opaque-refresh"}}}

// importServer is a server that takes accounts of any provider, and keeps what it was sent. refuses may answer an import instead.
type importServer struct {
	srServerConfig
	client  *http.Client
	imports []map[string]any
	refuses func(w http.ResponseWriter, body []byte) bool
}

func newImportServer(t *testing.T, start func(http.Handler) *httptest.Server) *importServer {
	t.Helper()
	s := &importServer{}
	server := start(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.AccountImportToken == "" && r.Header.Get("Authorization") != "" {
			t.Error("a machine with no token for the server sends one")
		}
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			if s.refuses != nil && s.refuses(w, body) {
				return
			}
			var got map[string]any
			_ = json.Unmarshal(body, &got)
			s.imports = append(s.imports, got)
		}
		_, _ = io.WriteString(w, `{"ok":true,"providers":["codex","claude","kimi"]}`)
	}))
	t.Cleanup(server.Close)
	s.srServerConfig, s.client = srServerConfig{Name: "team", URL: server.URL}, server.Client()
	return s
}

// A login goes to the server that was named and to nobody else: not to where that server sends it on, and not to the proxy of the
// person's shell, which is HTTPS_PROXY in http.DefaultTransport. A server that knows its callers by the tailnet needs no token.
func TestALoginGoesToItsServerAlone(t *testing.T) {
	overheard := 0
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { overheard++ }))
	defer other.Close()
	proxy, _ := url.Parse(other.URL)
	for name, start := range map[string]func(http.Handler) *httptest.Server{"http": httptest.NewServer, "https": httptest.NewTLSServer} {
		server := newImportServer(t, start)
		through := server.client.Transport.(*http.Transport).Clone()
		through.Proxy = http.ProxyURL(proxy)
		if err := (srRunner{client: &http.Client{Transport: through}}).uploadServerAccount(t.Context(), server.srServerConfig, secretLogin); err != nil || len(server.imports) != 1 {
			t.Errorf("%s, with a proxy in the shell: %v, and the server has %v", name, err, server.imports)
		}
		server.refuses = func(w http.ResponseWriter, _ []byte) bool {
			w.Header().Set("Location", other.URL)
			w.WriteHeader(http.StatusTemporaryRedirect)
			return true
		}
		if err := (srRunner{client: server.client}).uploadServerAccount(t.Context(), server.srServerConfig, secretLogin); err == nil || !strings.Contains(err.Error(), "307") {
			t.Errorf("%s, and the server sends it on: %v", name, err)
		}
	}
	if overheard != 0 {
		t.Errorf("somebody else was asked %d times", overheard)
	}
}

// A server says why it refuses, and may repeat what it was sent. A person pastes such an error into a chat or an issue.
func TestARefusedLoginShowsNoSecret(t *testing.T) {
	server := newImportServer(t, httptest.NewServer)
	server.refuses = func(w http.ResponseWriter, body []byte) bool {
		http.Error(w, "this server is full, and cannot take "+string(body)+" nor sk-live-abcdef nor eyJhbGciOiJSUzI1NiJ9.payload.sig", http.StatusBadRequest)
		return true
	}
	refused := srRunner{client: server.client}.uploadServerAccount(t.Context(), server.srServerConfig, secretLogin)
	// The key of a tenant stands in the path, and Go names the address in its error.
	unplugged := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("no route to host") }}
	away := srRunner{client: &http.Client{Transport: unplugged}}.uploadServerAccount(t.Context(), srServerConfig{Name: "team", URL: "https://subrouter.example.com", TenantKey: "srt_secret-tenant-key"}, secretLogin)
	if refused == nil || !strings.Contains(refused.Error(), "this server is full") || !strings.Contains(refused.Error(), `"provider":"codex"`) || away == nil || !strings.Contains(away.Error(), "no route to host") {
		t.Errorf("the reason is lost: %v; %v", refused, away)
	}
	for _, secret := range []string{"access-secret", "opaque-access", "opaque-refresh", "ann@example.com", "sk-live", "payload", "srt_secret"} {
		if said := fmt.Sprint(refused, away); strings.Contains(said, secret) {
			t.Errorf("the error shows %s: %s", secret, said)
		}
	}
}

// Nobody signs in in a browser for a server that cannot take the login: the login would be lost.
func TestNoSignInForAServerThatCannotTakeIt(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		says   string
		takes  accounts.Provider
	}{
		"from before Kimi":             {200, `{"ok":true,"providers":["codex"]}`, accounts.ProviderCodex},
		"knows no import":              {404, "", ""},
		"does not know who asks":       {401, "", ""},
		"does not let this one":        {403, "", ""},
		"cannot do it now":             {500, "", ""},
		"is something else altogether": {200, "<html>", ""},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.says)
		}))
		dialed := 0 // of anybody but this server, as Kimi for a sign-in
		signIn := &recordingSRCommandRunner{loginAuth: testCodexAuth("ann@example.com", "fresh")}
		runner := srRunner{store: accounts.CodexStore{Dir: t.TempDir()}, out: io.Discard, errOut: io.Discard, cmd: signIn,
			client: &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				if address != strings.TrimPrefix(server.URL, "http://") {
					dialed++
					return nil, errors.New("no network in this test")
				}
				return new(net.Dialer).DialContext(ctx, network, address)
			}}}}
		target := srServerConfig{Name: "home", URL: server.URL, AccountImportToken: "secret"}
		if err := runner.kimiRemoteLogin(t.Context(), target, "work"); err == nil || dialed > 0 {
			t.Errorf("a server that %s, for Kimi: %v, and somebody else was asked %d times", name, err, dialed)
		}
		if c.takes != accounts.ProviderCodex {
			if err := runner.serverLoginOne(t.Context(), target, false, codexLoginPin{}); err == nil || signIn.hasCommandPrefix("codex", "login") {
				t.Errorf("a server that %s, for Codex: %v, after %v", name, err, signIn.commands)
			}
		}
		server.Close()
	}

	// By plain http anybody on the way can read it. An address of the tailnet's range may be a carrier's, also where no token goes along.
	t.Setenv(tailscaleBinaryEnv, filepath.Join(t.TempDir(), "none"))
	for _, target := range []srServerConfig{{URL: "http://192.168.1.10:31415", AccountImportToken: "secret"}, {URL: "http://100.64.0.9:31415"}} {
		dialed, signIn := 0, &recordingSRCommandRunner{loginAuth: testCodexAuth("ann@example.com", "fresh")}
		runner := srRunner{store: accounts.CodexStore{Dir: t.TempDir()}, out: io.Discard, errOut: io.Discard, cmd: signIn,
			client: &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
				dialed++
				return nil, errors.New("no network in this test")
			}}}}
		if err := runner.serverLoginOne(t.Context(), target, false, codexLoginPin{}); err == nil || dialed > 0 || signIn.hasCommandPrefix("codex", "login") {
			t.Errorf("%s: %v, after %v, and it was asked %d times", target.URL, err, signIn.commands, dialed)
		}
	}
}

// Kimi binds a login to the device that signed in, so the device goes along. The daemon of the server has types of its own for what it
// is sent, and refuses a field that it does not know, so it is the real one here.
func TestAKimiLoginTakesItsDeviceAlong(t *testing.T) {
	sandboxHostConfig(t)
	offline := &http.Client{Transport: srRoundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("no network in this test") })}
	server := httptest.NewServer(proxy.Server{AccountRef: proxy.NewAccountRef(accounts.DefaultCodexStore(), nil, offline), AccountImportToken: "t"}.Handler())
	defer server.Close()
	runner, target := srRunner{client: server.Client()}, srServerConfig{Name: "home", URL: server.URL, AccountImportToken: "t"}
	login := agentkimi.CredentialInfo{AccessToken: "access-secret", RefreshToken: "refresh-secret", ExpiresAt: time.Now().Add(time.Hour), OAuthDeviceID: "0123456789abcdef"}
	if err := runner.uploadServerKimiAccount(t.Context(), target, "work", login); err != nil {
		t.Fatal(err)
	}
	if there, _, err := agentkimi.DefaultStore().ReadManagedCredential("work", time.Now()); err != nil || there.RefreshToken != login.RefreshToken || there.OAuthDeviceID != login.OAuthDeviceID {
		t.Errorf("the server has %+v, %v", there, err)
	}
	if err := runner.removeServerKimiAccount(t.Context(), target, "work"); err != nil {
		t.Fatal(err)
	}
	if _, still, err := agentkimi.DefaultStore().ReadManagedCredential("work", time.Now()); still || err != nil {
		t.Errorf("the server has it still, %v", err)
	}
}

// A server from before the field refuses the whole import over it. The browser
// sign-in is spent by then, so the login goes up without its date.
func TestAnOlderServerStillGetsTheLogin(t *testing.T) {
	for _, older := range []bool{false, true} {
		server := newImportServer(t, httptest.NewServer)
		server.refuses = func(w http.ResponseWriter, body []byte) bool {
			for _, field := range []string{"owner", "refreshTokenExpiresAt"} {
				if older && bytes.Contains(body, []byte(`"`+field+`"`)) {
					http.Error(w, `invalid account import body: unknown field "`+field+`" (client and server versions differ; update the older side)`, http.StatusBadRequest)
					return true
				}
			}
			return false
		}
		err := srRunner{client: server.client, out: io.Discard, errOut: io.Discard}.uploadServerClaudeAccount(t.Context(), server.srServerConfig, "work",
			agentclaude.CredentialInfo{AccessToken: "fake-access", RefreshToken: "fake-refresh", RefreshTokenExpiresAt: 1798456746577}, agentclaude.LoginOwner{Email: "work@example.com"})
		if sent := fmt.Sprint(server.imports); err != nil || !strings.Contains(sent, "fake-refresh") || strings.Contains(sent, "refreshTokenExpiresAt") == older || strings.Contains(sent, "work@example.com") == older {
			t.Errorf("older=%v: it has %s, %v", older, sent, err)
		}
	}
}

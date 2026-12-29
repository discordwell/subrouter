package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
)

// Every spelling of a Codex add, for this machine's pool and for the selected
// server alike: whether a login is begun, and whether the account that signs in,
// fresh@example.com, lands. The address that was typed is asked for whole, and
// what could never fit is refused before a browser opens. A _ is a space.
func TestCodexAdds(t *testing.T) {
	const browser, device, none = "a browser", "a code", "none"
	for line, want := range map[string]struct {
		login   string
		refusal string // "" when the account lands
	}{
		"add codex":                                             {browser, ""},
		"add openai":                                            {browser, ""},
		"codex add":                                             {browser, ""},
		"add codex --device-auth":                               {device, ""},
		"codex add --device-auth":                               {device, ""},
		"codex add fresh@example.com":                           {browser, ""},
		"add codex fresh@example.com":                           {browser, ""},
		"codex add --email fresh@example.com":                   {browser, ""},
		"codex add --email=fresh@example.com":                   {browser, ""},
		"add codex --device-auth --email fresh@example.com":     {device, ""},
		"add codex other@example.com":                           {browser, "logged in as fresh@example.com, expected other@example.com"},
		"add codex --email other@example.com":                   {browser, "logged in as fresh@example.com, expected other@example.com"},
		"add codex --email other@example.com --device-auth":     {device, "logged in as fresh@example.com, expected other@example.com"},
		"codex add --email sh@example.com":                      {browser, "logged in as fresh@example.com, expected sh@example.com"}, // a part of it
		"add codex --email status":                              {none, "is not an email"},
		"add codex --email=work":                                {none, "is not an email"},
		"add codex --device-auth --email true":                  {none, "is not an email"},
		"add codex someone":                                     {none, "is not an email"},
		"codex add <a@example.com>":                             {none, "give the address alone: a@example.com"},
		"codex add Alice_<a@example.com>":                       {none, "give the address alone: a@example.com"},
		"codex add --email=Alice_<a@example.com>":               {none, "give the address alone: a@example.com"},
		"add codex --email a@example.com --email b@example.com": {none, "usage: sr codex add"},
		"add codex fresh@example.com other@example.com":         {none, "usage: sr codex add"},
		"add codex --email fresh@example.com stray":             {none, "usage: sr codex add"},
		"add codex --bogus":                                     {none, "usage: sr codex add"},
	} {
		for _, server := range []bool{false, true} {
			runner, fake, box := newCodexBoxMachine(t, "fresh@example.com")
			if !server {
				t.Setenv("SUBROUTER_CODEX_SERVER", "local")
			}
			// A record of before isolated logins, which a landed one replaces.
			saveCodexRecord(t, runner.store, "fresh@example.com", "", testCodexAuth("fresh@example.com", "acct_fresh"))
			args := strings.Fields(line)
			for i := range args {
				args[i] = strings.ReplaceAll(args[i], "_", " ")
			}
			before := generationOf(runner.store)
			err := runner.run(context.Background(), args)
			if (err == nil) != (want.refusal == "") || err != nil && !strings.Contains(err.Error(), want.refusal) {
				t.Errorf("sr %s, on a server %v: %v, want %q", line, server, err, want.refusal)
			}
			login := map[bool]string{true: device, false: browser}[fake.hasCommand("codex", "login", "--device-auth")]
			if !fake.hasCommandPrefix("codex", "login") {
				login = none
			}
			if login != want.login {
				t.Errorf("sr %s, on a server %v, asks for %s to sign in, want %s", line, server, login, want.login)
			}
			record, _, err := runner.store.FindStored("fresh@example.com")
			if err != nil {
				t.Fatal(err)
			}
			here := record.OAuthCredentialOrigin == accounts.CodexOAuthOriginIsolatedServerLogin
			if landed := want.refusal == ""; box.imported() != (landed && server) || here != (landed && !server) {
				t.Errorf("sr %s, on a server %v: it landed here %v, there %v", line, server, here, box.imported())
			}
			if here && generationOf(runner.store) == before {
				t.Errorf("after sr %s the running daemon goes on with the old login", line)
			}
		}
	}
}

// A server add runs the one isolated login this machine's pool does
// (PATCHES §136). Its own copy accepted a login with no refresh token and
// uploaded it, which the server cannot serve.
func TestSRAddCodexToTheServerNeedsACompleteLogin(t *testing.T) {
	runner, fake, box := newCodexBoxMachine(t, "fresh@example.com")
	fake.loginAuth.Tokens.RefreshToken = ""
	err := runner.run(context.Background(), []string{"codex", "add"})
	if err == nil || !strings.Contains(err.Error(), "codex login did not write complete OAuth auth") {
		t.Fatalf("an incomplete login was not refused: %v", err)
	}
	if box.imported() {
		t.Fatal("an incomplete login was uploaded to the server")
	}
	if out := runner.out.(*bytes.Buffer).String(); !strings.Contains(out, "Opening isolated Codex OAuth login for server home...") {
		t.Fatalf("the login does not say which server it is for:\n%s", out)
	}
}

// recordingImportBox is a server that accepts the account-import preflight and
// records whether an account was actually uploaded.
type recordingImportBox struct {
	*httptest.Server
	mu      sync.Mutex
	uploads int
}

func (b *recordingImportBox) imported() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.uploads > 0
}

func newCodexBoxMachine(t *testing.T, loginEmail string) (srRunner, *recordingSRCommandRunner, *recordingImportBox) {
	t.Helper()
	sandboxHostConfig(t)
	t.Setenv("SUBROUTER_CODEX_SERVER", "")
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	store := accounts.DefaultCodexStore()
	box := &recordingImportBox{}
	box.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != serverAccountImportPath {
			http.Error(w, "unexpected path", http.StatusNotFound)
			return
		}
		if req.Method == http.MethodPost {
			box.mu.Lock()
			box.uploads++
			box.mu.Unlock()
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(box.Close)
	boxesHere(t, config.Box{Name: "home", Address: box.URL, AdminToken: "t"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "home")
	fake := &recordingSRCommandRunner{loginAuth: testCodexAuth(loginEmail, "acct_fresh")}
	var out bytes.Buffer
	return srRunner{
		program: "sr", store: store, in: strings.NewReader(""), out: &out, errOut: &out,
		cmd: fake, client: box.Client(),
	}, fake, box
}

// boxOnlyTransport refuses every host except the allowed ones, so a regression
// that reaches cmux.com or a box fails loudly instead of touching the network.
// pinnable is the same guard as an *http.Transport whose dialer refuses every
// other address: upstream's protected control requests clone and pin the
// client's transport and refuse any RoundTripper they cannot clone.
type boxOnlyTransport struct {
	t       *testing.T
	allowed map[string]bool
}

func (b boxOnlyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !b.allowed[req.URL.Host] {
		b.t.Errorf("request escaped to %s %s", req.Method, req.URL)
		return nil, errors.New("test transport: host not allowed")
	}
	return http.DefaultTransport.RoundTrip(req)
}

func (b boxOnlyTransport) pinnable() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	dial := (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if !b.allowed[address] {
			b.t.Errorf("request escaped to %s", address)
			return nil, errors.New("test transport: host not allowed")
		}
		return dial(ctx, network, address)
	}
	return transport
}

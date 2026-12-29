package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	agentqwen "github.com/discordwell/subrouter/internal/agents/qwen"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/tenant"
)

// A credential field that secrets leaves out passes through every redaction of
// a server's error text.
func TestServerConfigSecretsNamesEveryCredential(t *testing.T) {
	var server srServerConfig
	fields := reflect.ValueOf(&server).Elem()
	var credentials []string
	for i := range fields.NumField() {
		field := fields.Type().Field(i)
		if !field.IsExported() || field.Type.Kind() != reflect.String {
			continue
		}
		if name := field.Name; strings.HasSuffix(name, "Token") || strings.HasSuffix(name, "Key") || strings.HasSuffix(name, "Secret") {
			fields.Field(i).SetString("credential-of-" + name)
			credentials = append(credentials, name)
		}
	}
	if len(credentials) < 2 {
		t.Fatalf("found only %q; the scan no longer sees the credential fields", credentials)
	}
	secrets := server.secrets()
	for _, name := range credentials {
		if !slices.Contains(secrets, "credential-of-"+name) {
			t.Errorf("srServerConfig.%s is a credential that secrets() leaves out", name)
		}
	}
}

// What this machine asks a server goes to that server alone, whatever it sends the request on to, and the error names no key of a
// tenant, which stands in the address. Each request goes by the same way (doServerAdmin), but words its own error.
func TestARequestToAServerGoesNowhereElse(t *testing.T) {
	root := t.TempDir()
	if err := agentqwen.SaveConsoleCredentialIn(root, "qwen-token:work", agentqwen.ConsoleCredential{AccessToken: "console-secret", ConsoleRegion: "ap-southeast-1", ConsoleSite: "international"}); err != nil {
		t.Fatal(err)
	}
	overheard := 0
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { overheard++ }))
	defer other.Close()
	sendsOn := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer sendsOn.Close()
	for name, ask := range map[string]func(srRunner, srServerConfig) error{
		"accounts": func(r srRunner, s srServerConfig) error { _, err := r.fetchServerAccounts(t.Context(), s); return err },
		"usage": func(r srRunner, s srServerConfig) error {
			_, _, err := r.fetchServerUsageStatuses(t.Context(), s)
			return err
		},
		"Qwen": func(r srRunner, s srServerConfig) error {
			return r.syncQwenConsoleToServer(t.Context(), root, s, "qwen-token:work")
		},
	} {
		if err := ask(srRunner{client: sendsOn.Client(), out: io.Discard}, srServerConfig{Name: "team", URL: sendsOn.URL, AccountImportToken: "admin-secret"}); err == nil || !strings.Contains(err.Error(), "307") || overheard != 0 {
			t.Errorf("%s: %v, and somebody else was asked %d times", name, err, overheard)
		}
		for _, server := range []srServerConfig{{Name: "team", URL: deadServerURL + "/t/srt_tenant_secret"}, {Name: "team", URL: deadServerURL, TenantKey: "srt_tenant_secret"}} {
			if err := ask(srRunner{client: &http.Client{}, out: io.Discard}, server); err == nil || strings.Contains(err.Error(), "srt_tenant_secret") {
				t.Errorf("%s, with nobody at the address: %v", name, err)
			}
		}
	}
}

// What sr shows of a server. It reads the page that the server's daemon has anyway: a reading of its own would ask the provider for
// each account again. The accounts of this machine are none of the server's, and stable keys are for whoever asks for them.
func TestWhatIsShownOfAServer(t *testing.T) {
	sandboxHostConfig(t)
	t.Setenv("COLUMNS", "200")
	account := proxy.AccountStatus{ID: "codex-owner-remote", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Email: "remote@example.com", AuthValid: true}
	named := account
	named.ID, named.Email, named.Label = "codex-owner-two", "codex-owner-two", "two@example.com [team]"
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer secret-token" || req.URL.RawQuery != "" {
			t.Errorf("it was asked for %s with %q", req.URL, req.Header.Get("Authorization"))
		}
		switch req.URL.Path {
		case "/_subrouter/accounts":
			_ = json.NewEncoder(w).Encode([]proxy.AccountStatus{account, named})
		case "/_subrouter/usage-status":
			_ = json.NewEncoder(w).Encode([]proxy.AccountUsageStatus{{AccountStatus: account, PlanType: "pro", Windows: codexWindows(20),
				ComplimentaryReset: &accounts.ComplimentaryResetInfo{Known: true, Available: true}}})
		default:
			_, _ = io.WriteString(w, `{"requests":0,"throttled":0}`)
		}
	}))
	defer remote.Close()
	saveCodexRecord(t, accounts.DefaultCodexStore(), "local@example.com", "", testCodexAuth("local@example.com", "acct_local"))
	boxesHere(t, config.Box{Name: "team", Address: remote.URL, AdminToken: "secret-token"}, config.Box{Name: "other", Address: deadServerURL, AdminToken: "secret-token"})
	for name, test := range map[string]struct {
		line, box, older string // the box in SUBROUTER_SERVER and the one in SUBROUTER_CODEX_SERVER, its name before
		says             []string
		never            string
	}{
		"the page of a box":                             {"box status team", "", "", []string{"remote@example.com", "80%", "avail"}, "local@"},
		"one account of it":                             {"remote@example.com", "", "team", []string{"remote@example.com", "80%"}, "local@"},
		"its list":                                      {"list", "", "team", []string{"Server: team", "remote@example.com", "two@example.com [team]"}, "codex-owner"},
		"its list with the keys":                        {"list --ids", "", "team", []string{"remote@example.com [codex-owner-remote]"}, "local@"},
		"the newer name of the setting":                 {"list", "team", "other", []string{"Server: team"}, "local@"},
		"the word local, and it is asked":               {"list", "", "local", []string{"local@example.com"}, "remote@"},
		"a switch, which only a machine has for itself": {"switch remote@example.com", "", "team", []string{"will not edit local Codex state"}, ""},
	} {
		t.Setenv("SUBROUTER_SERVER", test.box)
		t.Setenv("SUBROUTER_CODEX_SERVER", test.older)
		var out bytes.Buffer
		err := srRunner{program: "sr", store: accounts.DefaultCodexStore(), out: &out, errOut: &out, client: remote.Client()}.run(t.Context(), strings.Fields(test.line))
		said := fmt.Sprint(out.String(), err)
		if slices.ContainsFunc(test.says, func(s string) bool { return !strings.Contains(said, s) }) || test.never != "" && strings.Contains(said, test.never) {
			t.Errorf("%s: it says, and should say %q and not %q:\n%s", name, test.says, test.never, said)
		}
	}
}

// A row of the page keeps what the daemon said beside a reading that failed: the last figures, and that nobody should begin a chat there.
func TestARowWhoseReadingFailed(t *testing.T) {
	of := func(status proxy.AccountStatus, plan string) srUsageRow {
		status.AuthChecked, status.AuthValid = true, true
		return usageRowsFromServerUsageStatuses([]proxy.AccountUsageStatus{{AccountStatus: status, PlanType: plan, Windows: claudeWindows(25, 40)}})[0]
	}
	for _, fault := range []string{"usage fetch failed: 401 Unauthorized", "usage fetch failed: 429 Too Many Requests"} {
		if row := of(proxy.AccountStatus{ID: "work", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Error: fault}, "max"); row.err == nil || row.headroom != 0.6 || row.gtoRecommended {
			t.Errorf("after %q: %+v", fault, row)
		}
	}
	if row := of(proxy.AccountStatus{Provider: accounts.ProviderCodex, Error: "read account store: permission denied"}, ""); row.err == nil || row.email == "" {
		t.Errorf("an error of the whole server is lost: %+v", row)
	}
	for said, shown := range map[string]string{"": "unknown", "claude": "unknown", "max": "max"} { // it says "claude" where it knows no plan
		if row := of(proxy.AccountStatus{ID: "work", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth}, said); row.planType != shown {
			t.Errorf("the plan %q is called %q", said, row.planType)
		}
	}
}

// Codex signs out whoever was signed in where somebody signs in. So a login for a pool is made in a folder of its own, that nobody
// else can read and that goes again, and your own login is never touched. The pool that it is for gets it whole, with the word that it
// was made for it, or the daemon there serves nobody with it. One for another machine is kept nowhere else: its refresh token works
// once. None is begun for a box that cannot take it, and an incomplete one or one of somebody else lands nowhere.
func TestACodexLoginIsMadeApartFromYourOwn(t *testing.T) {
	const here, box, hosted, team = "local", "home", "hosted", "team"
	incomplete := func(a *accounts.CodexAuthFile) { a.Tokens.RefreshToken = "" }
	for name, test := range map[string]struct {
		pool, line    string
		breaks        func(*accounts.CodexAuthFile)
		answer        int
		begins, lands bool
	}{
		"here":                             {here, "add codex", nil, 200, true, true},
		"for a box":                        {box, "add codex", nil, 200, true, true},
		"for a box, by a code":             {box, "codex add --device-auth", nil, 200, true, true},
		"for hosted storage":               {hosted, "codex add fresh@example.com", nil, 200, true, true},
		"for a team":                       {team, "account add codex --email fresh@example.com", nil, 200, true, true},
		"incomplete, here":                 {here, "add codex", incomplete, 200, true, false},
		"incomplete, for a box":            {box, "add codex", incomplete, 200, true, false},
		"incomplete, for a team":           {team, "account add codex", incomplete, 200, true, false},
		"of somebody else, here":           {here, "add codex other@example.com", nil, 200, true, false},
		"of somebody else, for a box":      {box, "add codex other@example.com", nil, 200, true, false},
		"of somebody else, for a team":     {team, "add codex other@example.com", nil, 200, true, false},
		"with no address, for a team":      {team, "codex add work", nil, 200, false, false},
		"for a box that takes nothing now": {box, "add codex", nil, 503, false, false},
		"the same, with no provider named": {box, "add", nil, 503, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			sandboxHostConfig(t)
			store := accounts.DefaultCodexStore()
			fresh := testCodexAuth("fresh@example.com", "acct_new")
			id, _ := accounts.CodexOAuthIdentifier(fresh)
			if test.breaks != nil {
				test.breaks(&fresh)
			}
			saveCodexRecord(t, store, "me@example.com", accounts.CodexOAuthOriginIsolatedServerLogin, testCodexAuth("me@example.com", "acct_me"))
			writeActiveCodex(t, testCodexAuth("me@example.com", "acct_own"))
			own := codexFile(t)
			// Hosted storage renews what it gets before it keeps it, and says itself that the login is its own.
			registry := tenant.NewRegistry(t.TempDir())
			created, key, err := registry.Create(hosted)
			if err != nil {
				t.Fatal(err)
			}
			renewed := *fresh.Tokens
			renewed.RefreshToken = "renewed-there"
			tenants := &proxy.MultiTenant{Registry: registry, Base: proxy.Server{Transport: srRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				body, _ := json.Marshal(renewed)
				return srJSONResponse(req, http.StatusOK, string(body)), nil
			})}}
			ofTenants := tenants.Handler(tenants.Base.Handler())
			var landed []accounts.StoredCodexAccount
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var forBox struct { // by the names that the box reads (internal/proxy)
					Provider string                       `json:"provider"`
					Codex    *accounts.StoredCodexAccount `json:"codex"`
				}
				var forTeam struct {
					AccountID, OAuthCredentialOrigin string
					Tokens                           struct{ AccessToken, RefreshToken, IDToken string }
				}
				switch post := req.Method == http.MethodPost; {
				case strings.HasPrefix(req.URL.Path, "/t/"):
					ofTenants.ServeHTTP(w, req)
				case req.URL.Path == "/api/subrouter/accounts" && post && json.NewDecoder(req.Body).Decode(&forTeam) == nil:
					landed = append(landed, accounts.StoredCodexAccount{Email: forTeam.AccountID, OAuthCredentialOrigin: accounts.CodexOAuthCredentialOrigin(forTeam.OAuthCredentialOrigin),
						Auth: accounts.CodexAuthFile{Tokens: &accounts.CodexTokens{AccessToken: forTeam.Tokens.AccessToken, RefreshToken: forTeam.Tokens.RefreshToken, IDToken: forTeam.Tokens.IDToken}}})
					_, _ = io.WriteString(w, `{"account":{"id":"one","kind":"codex","label":"one"}}`)
				case req.URL.Path == serverAccountImportPath:
					if w.WriteHeader(test.answer); post && json.NewDecoder(req.Body).Decode(&forBox) == nil && forBox.Provider == "codex" && forBox.Codex != nil && req.Header.Get("Authorization") == "Bearer import-secret" {
						landed = append(landed, *forBox.Codex)
					}
					_, _ = io.WriteString(w, `{"ok":true}`)
				default:
					_, _ = io.WriteString(w, `[]`)
				}
			}))
			defer server.Close()
			t.Setenv("SUBROUTER_CODEX_SERVER", "")
			storage := broker.Config{Version: 1, BaseURL: server.URL, AccessToken: "access", RefreshToken: "refresh", TeamID: "team-1", TeamName: "Team", CredentialSource: broker.CredentialSource(test.pool)}
			switch test.pool {
			case hosted:
				storage.BaseURL, storage.HostedURL, storage.TenantKey = "https://cmux.com", server.URL, key
				fallthrough
			case team:
				if err := broker.SaveConfig(os.Getenv("SUBROUTER_CLOUD_CONFIG"), storage); err != nil {
					t.Fatal(err)
				}
			case box: // whoever names a box needs no setting of another storage, torn or not
				putFile(t, os.Getenv("SUBROUTER_CLOUD_CONFIG"), "{")
				fallthrough
			default:
				boxesHere(t, config.Box{Name: box, Address: server.URL, AdminToken: "import-secret"})
				t.Setenv("SUBROUTER_CODEX_SERVER", test.pool)
			}
			madeIn := ""
			signIn := &recordingSRCommandRunner{loginAuth: fresh, onLogin: func(env []string) {
				madeIn = filepath.Dir(authPathFromEnv(env))
				if info, err := os.Stat(madeIn); err != nil || info.Mode().Perm() != 0o700 || madeIn == os.Getenv("CODEX_HOME") {
					t.Errorf("it is made in %s, %v", madeIn, err)
				}
			}}
			var out bytes.Buffer
			err = srRunner{program: "sr", store: store, in: strings.NewReader(""), out: &out, errOut: &out, cmd: signIn}.run(t.Context(), strings.Fields(test.line))
			if (err == nil) != test.lands || (madeIn != "") != test.begins || signIn.hasCommand("codex", "login", "--device-auth") != strings.Contains(test.line, "device") {
				t.Errorf("it ends with %v, after %v\n%s", err, signIn.commands, out.String())
			}
			if _, err := os.Stat(madeIn); madeIn != "" && !os.IsNotExist(err) {
				t.Errorf("the folder of the login is still there: %v", err)
			}
			if !bytes.Equal(own, codexFile(t)) {
				t.Error("your own login changed")
			}
			all, err := store.ListStored()
			if err != nil {
				t.Fatal(err)
			}
			wants, tokens := accounts.CodexOAuthOriginIsolatedServerLogin, *fresh.Tokens
			switch all = slices.DeleteFunc(all, func(a accounts.StoredCodexAccount) bool { return a.Email == "me@example.com" }); test.pool {
			case here:
				landed, all = all, nil
			case hosted:
				if landed, err = (accounts.CodexStore{Dir: filepath.Join(registry.Dir(created.ID), "codex", "accounts")}).ListStored(); err != nil {
					t.Fatal(err)
				}
				wants, tokens = accounts.CodexOAuthOriginServerAttested, renewed
			}
			if len(all) > 0 {
				t.Errorf("a login for another machine was kept here: %d", len(all))
			}
			if test.lands != (len(landed) == 1) || test.lands && (landed[0].Email != id || landed[0].OAuthCredentialOrigin != wants || landed[0].Auth.Tokens.RefreshToken != tokens.RefreshToken ||
				landed[0].Auth.Tokens.AccessToken != tokens.AccessToken || landed[0].Auth.Tokens.IDToken != tokens.IDToken) {
				t.Errorf("%d landed, of the wrong account, not marked as made for the pool, or not whole", len(landed)) // the tokens are not for a log
			}
			for _, token := range []string{fresh.Tokens.AccessToken, fresh.Tokens.IDToken, "refresh-acct_new"} {
				if strings.Contains(out.String(), token) {
					t.Error("a token was printed")
				}
			}
		})
	}
}

// A setup token that Anthropic does not take, or that could not be tried, is kept nowhere, and the command says so, for a box as well.
func TestASetupTokenThatFailsIsNotKept(t *testing.T) {
	for _, pool := range []string{"local", "home"} {
		sandboxHostConfig(t)
		boxesHere(t, config.Box{Name: "home", Address: deadServerURL, AdminToken: "t"})
		t.Setenv("SUBROUTER_CODEX_SERVER", pool)
		asked := ""
		client := &http.Client{Transport: srRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			asked = request.URL.Host
			return nil, errors.New("no network in this test")
		})}
		runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: io.Discard, errOut: io.Discard, client: client}
		err := runner.run(t.Context(), []string{"claude", "add", "work", "--token", testSetupToken, "--new"})
		if _, kept := agentclaude.DefaultStore().FindProfile("work"); err == nil || asked != "api.anthropic.com" || kept {
			t.Errorf("for %s: %v, after a question to %q, and it is kept: %t", pool, err, asked, kept)
		}
	}
}

// Two logins at one time would share the port on which the browser comes back, so the second waits, and says so.
func TestASecondLoginWaitsForTheFirst(t *testing.T) {
	sandboxHostConfig(t)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"ok":true}`) }))
	defer remote.Close()
	server := srServerConfig{Name: "team", URL: remote.URL, AccountImportToken: "import-secret"}
	login := func(cmd *recordingSRCommandRunner, out io.Writer) error {
		return srRunner{program: "sr", store: accounts.DefaultCodexStore(), out: out, errOut: out, cmd: cmd, client: remote.Client()}.serverLoginOne(t.Context(), server, true, codexLoginPin{})
	}
	waits := &signalingWriter{marker: "waiting...", seen: make(chan struct{})}
	second, ended := &recordingSRCommandRunner{loginAuth: testCodexAuth("two@example.com", "acct_two")}, make(chan error, 1)
	first := &recordingSRCommandRunner{loginAuth: testCodexAuth("one@example.com", "acct_one"), onLogin: func([]string) {
		go func() { ended <- login(second, waits) }()
		select {
		case <-waits.seen:
		case err := <-ended:
			ended <- err
			t.Error("the second did not say that it waits")
		case <-time.After(10 * time.Second):
			t.Error("the second says nothing")
		}
		if second.hasCommandPrefix("codex") {
			t.Error("the second began while the first was at it")
		}
	}}
	if err := login(first, io.Discard); err != nil {
		t.Error(err)
	}
	if err := <-ended; err != nil || !second.hasCommandPrefix("codex", "login") {
		t.Errorf("the second ends with %v", err)
	}
}

type recordingSRCommandRunner struct {
	mu                  sync.Mutex
	loginAuth           accounts.CodexAuthFile
	loginAuths          []accounts.CodexAuthFile
	onLogin             func(env []string)
	commands            [][]string
	envs                [][]string
	failCommandPrefixes []failCommandPrefix
}

func (r *recordingSRCommandRunner) Run(ctx context.Context, name string, args []string, stdin io.Reader, stdout io.Writer, stderr io.Writer) error {
	return r.RunWithEnv(ctx, name, args, nil, stdin, stdout, stderr)
}

func (r *recordingSRCommandRunner) RunWithEnv(_ context.Context, name string, args []string, env []string, _ io.Reader, _ io.Writer, _ io.Writer) error {
	r.mu.Lock()
	command := append([]string{name}, args...)
	r.commands = append(r.commands, command)
	r.envs = append(r.envs, append([]string(nil), env...))
	for i := range r.failCommandPrefixes {
		failure := &r.failCommandPrefixes[i]
		if failure.times > 0 && commandHasPrefix(command, failure.prefix) {
			failure.times--
			err := failure.err
			r.mu.Unlock()
			return err
		}
	}
	loginAuth := r.loginAuth
	if name == "codex" && len(args) > 0 && args[0] == "login" {
		if len(r.loginAuths) > 0 {
			loginAuth = r.loginAuths[0]
			r.loginAuths = r.loginAuths[1:]
		}
		onLogin := r.onLogin
		r.mu.Unlock()
		if onLogin != nil {
			onLogin(env)
		}
		body, err := jsonMarshalIndent(loginAuth)
		if err != nil {
			return err
		}
		path := authPathFromEnv(env)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		return os.WriteFile(path, body, 0o600)
	}
	r.mu.Unlock()
	return nil
}

func authPathFromEnv(env []string) string {
	for _, item := range env {
		if strings.HasPrefix(item, "CODEX_HOME=") {
			return filepath.Join(strings.TrimPrefix(item, "CODEX_HOME="), "auth.json")
		}
	}
	return accounts.DefaultCodexAuthPath()
}

type failCommandPrefix struct {
	prefix []string
	times  int
	err    error
}

func (r *recordingSRCommandRunner) Output(context.Context, string, []string) ([]byte, error) {
	return nil, nil
}

func (r *recordingSRCommandRunner) hasEnvPrefix(prefix string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, env := range r.envs {
		for _, item := range env {
			if strings.HasPrefix(item, prefix) {
				return true
			}
		}
	}
	return false
}

func (r *recordingSRCommandRunner) hasCommand(parts ...string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, command := range r.commands {
		if len(command) != len(parts) {
			continue
		}
		matches := true
		for i := range parts {
			if command[i] != parts[i] {
				matches = false
				break
			}
		}
		if matches {
			return true
		}
	}
	return false
}

func (r *recordingSRCommandRunner) hasCommandPrefix(parts ...string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, command := range r.commands {
		if commandHasPrefix(command, parts) {
			return true
		}
	}
	return false
}

func commandHasPrefix(command []string, parts []string) bool {
	if len(command) < len(parts) {
		return false
	}
	for i := range parts {
		if command[i] != parts[i] {
			return false
		}
	}
	return true
}

func jsonMarshalIndent(value any) ([]byte, error) {
	return json.MarshalIndent(value, "", "  ")
}

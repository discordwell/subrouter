package main

// The 2026-09 grammar pass (PATCHES 22): upstream's
// provider-first grammar, `sr claude addr` for the refresh-token login, our
// verbs re-homed under `sr claude`, and the one invariant layered on top --
// a refresh-token credential is never left in two places.
//
// Every test here drives runForProgram, the entry point `sr` and `subrouter`
// share, on a sandboxed machine whose `claude`, `codex`, `security`,
// `launchctl` and `open` are stubs first on PATH. A real login can never run:
// the stub `claude` completes an OAuth login by writing a credential file, the
// stub `codex` writes a canned auth.json, and Anthropic's setup-token probe is
// replaced (verifyClaudeSetupToken). Servers are httptest boxes on 127.0.0.1
// that record every request; the "local daemon" is one too, so a verb that
// wrongly takes a launch path is visible as a hit on it rather than as a probe
// of the developer's real 127.0.0.1:31415.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	agentgrok "github.com/discordwell/subrouter/internal/agents/grok"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

const grammarLoginEmail = "someone@example.com"

// grammarBox is a server that accepts account imports, reports what it holds
// in usage-status and its registry, and deletes on request.
type grammarBox struct {
	*httptest.Server
	name string

	mu       sync.Mutex
	requests []string
	held     map[string]agentclaude.CredentialInfo
	deleted  []string

	failImport bool // answer the upload with a 500
	unusable   bool // report every held account auth_valid=false
	// noDates is a build before PATCHES §159: it refuses an import that has the
	// login's end date, and its usage-status has none. cutImport ends the
	// upload's connection with no answer, after the import or, with
	// failImport, before it. unchecked is a sweep that has not reached the
	// logins. down answers the import's preflight with a 503, noList the list of
	// accounts with a 500, and revoked everything with a 401. omits is a
	// usage-status without the accounts that the list has.
	noDates, cutImport, unchecked, down, noList, revoked, omits bool
	// failing has, for an account that the box cannot use, what its
	// usage-status says about it.
	failing map[string]string

	// onImport and onUsageStatus run inside the request, before it is
	// answered, while the box's lock is held: what a test makes happen on
	// this machine during the upload, or during the move's check.
	onImport      func()
	onUsageStatus func()
	onPreflight   func()
	// others are non-Claude accounts the registry and usage-status list
	// beside what it holds.
	others []proxy.AccountStatus
	// codex is the box's stored-credential store, which its DELETE searches
	// as the real route does (plantCodex fills it). olderBuild makes the
	// DELETE a build before PATCHES §136: it ignores provider, takes only the
	// bare account as confirm, and sends no codex_label.
	codex      accounts.CodexStore
	olderBuild bool
	// peerNames, when set, is what a daemon of this build answers on
	// proxy.PeerAccountNamesPath: the names its peers hold. Unset, the route
	// is missing, as on a daemon from before it.
	peerNames []proxy.PeerAccountName
}

func (b *grammarBox) serve(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.requests = append(b.requests, r.Method+" "+r.URL.Path)
	if b.revoked {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == serverAccountImportPath && r.Method == http.MethodGet:
		if b.onPreflight != nil {
			b.onPreflight()
		}
		if b.down {
			http.Error(w, "restarting", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"providers":["claude","codex"]}`))
	case r.URL.Path == serverAccountImportPath && r.Method == http.MethodPost:
		if b.cutImport {
			defer panic(http.ErrAbortHandler)
		}
		if b.failImport {
			http.Error(w, `{"error":"boom"}`, http.StatusInternalServerError)
			return
		}
		var body serverAccountImportRequest
		err := json.NewDecoder(r.Body).Decode(&body)
		if err == nil && body.Codex != nil {
			_ = b.codex.SaveStored(*body.Codex)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		if err != nil || body.Claude == nil {
			http.Error(w, `{"error":"bad import"}`, http.StatusBadRequest)
			return
		}
		if b.noDates && body.Claude.Credential.RefreshTokenExpiresAt != 0 {
			http.Error(w, `invalid account import body: unknown field "refreshTokenExpiresAt" (client and server versions differ; update the older side)`, http.StatusBadRequest)
			return
		}
		b.held[body.Claude.Name] = body.Claude.Credential
		delete(b.failing, body.Claude.Name)
		if b.onImport != nil {
			b.onImport()
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	case r.URL.Path == "/_subrouter/usage-status" && r.Method == http.MethodGet:
		if b.onUsageStatus != nil {
			b.onUsageStatus()
		}
		statuses := []proxy.AccountUsageStatus{}
		for name, credential := range b.held {
			if b.omits {
				break
			}
			statuses = append(statuses, proxy.AccountUsageStatus{
				AccountStatus: proxy.AccountStatus{ID: name, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, AuthChecked: !b.unchecked, AuthValid: !b.unusable && !b.unchecked && b.failing[name] == "", Error: b.failing[name]},
				LoginEndsAt:   credential.LoginEndsAt(),
			})
		}
		for _, other := range b.others {
			statuses = append(statuses, proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{ID: other.ID, Provider: other.Provider, AuthMode: other.AuthMode, AuthChecked: true, AuthValid: true}})
		}
		_ = json.NewEncoder(w).Encode(statuses)
	case r.URL.Path == proxy.PeerAccountNamesPath && r.Method == http.MethodGet && b.peerNames != nil:
		_ = json.NewEncoder(w).Encode(b.peerNames)
	case r.URL.Path == "/_subrouter/accounts" && r.Method == http.MethodGet && b.noList:
		http.Error(w, "boom", http.StatusInternalServerError)
	case r.URL.Path == "/_subrouter/accounts" && r.Method == http.MethodGet:
		held := append([]proxy.AccountStatus{}, b.others...)
		for name := range b.held {
			held = append(held, proxy.AccountStatus{ID: name, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth})
		}
		stored, _ := b.codex.ListStored()
		for _, account := range stored {
			held = append(held, proxy.AccountStatus{ID: account.Email, Provider: accounts.ProviderCodex,
				AuthMode: accounts.AuthModeOAuth, Email: account.LoginEmail(), Label: account.DisplayName()})
		}
		_ = json.NewEncoder(w).Encode(held)
	case r.URL.Path == "/_subrouter/accounts" && r.Method == http.MethodDelete:
		// The real route (internal/proxy handleAccountDelete): confirm
		// repeats the account, as "<provider>:<account>" with provider;
		// without provider the Codex store by its loose match, then the
		// Claude registry by exact name; provider=codex a Codex account by
		// its whole name only; provider=claude the registry only. A build
		// before §136 ignores provider and takes only the bare confirm.
		name := r.URL.Query().Get("account")
		provider := r.URL.Query().Get("provider")
		if b.olderBuild {
			provider = ""
		}
		confirm := name
		if provider != "" {
			confirm = provider + ":" + name
		}
		if r.URL.Query().Get("confirm") != confirm && provider == "" {
			http.Error(w, "confirm must repeat the account id", http.StatusBadRequest)
			return
		}
		if r.URL.Query().Get("confirm") != confirm {
			http.Error(w, "with provider, confirm must be the provider, a colon and the account id", http.StatusBadRequest)
			return
		}
		removedFrom := []string{}
		reply := map[string]any{"ok": true, "account": name}
		if provider != "claude" {
			remove := b.codex.RemoveStoredKey
			if provider == "codex" {
				remove = func(name string) (accounts.StoredCodexAccount, bool, error) {
					account, ok, err := b.codex.FindStoredByName(name)
					if err != nil || !ok || account.ProviderOrDefault() != accounts.ProviderCodex {
						return accounts.StoredCodexAccount{}, false, err
					}
					return b.codex.RemoveStoredKey(account.Email)
				}
			}
			account, ok, err := remove(name)
			if errors.Is(err, accounts.ErrAmbiguousStoredName) {
				http.Error(w, `{"error":"ambiguous"}`, http.StatusConflict)
				return
			}
			if err != nil {
				http.Error(w, `{"error":"remove account"}`, http.StatusInternalServerError)
				return
			}
			if ok {
				removedFrom = append(removedFrom, "codex")
				if !b.olderBuild {
					reply["codex_label"] = account.DisplayName()
				}
			}
		}
		if _, ok := b.held[name]; ok && provider != "codex" {
			delete(b.held, name)
			b.deleted = append(b.deleted, name)
			removedFrom = append(removedFrom, "claude")
		}
		if len(removedFrom) == 0 && provider == "codex" {
			// What the name is held as instead, as the real route says.
			heldAs := []string{}
			if account, ok, _ := b.codex.FindStoredByName(name); ok && account.ProviderOrDefault() != accounts.ProviderCodex {
				heldAs = append(heldAs, string(account.ProviderOrDefault()))
			}
			if _, ok := b.held[name]; ok {
				heldAs = append(heldAs, "claude")
			}
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "account not found", "held_as": heldAs})
			return
		}
		if len(removedFrom) == 0 {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		reply["removed_from"] = removedFrom
		_ = json.NewEncoder(w).Encode(reply)
	default:
		http.Error(w, `{"error":"fake box refuses this"}`, http.StatusNotFound)
	}
}

func (b *grammarBox) holds(name string) (agentclaude.CredentialInfo, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	credential, ok := b.held[name]
	return credential, ok
}

// plant puts an account on the box without an upload.
func (b *grammarBox) plant(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.held[name] = agentclaude.CredentialInfo{AccessToken: "server-copy-of-" + name}
}

// plantCodex stores a Codex OAuth account on the box under key, signed in as
// login.
func (b *grammarBox) plantCodex(t *testing.T, key, login string) {
	t.Helper()
	if err := b.codex.SaveStored(accounts.StoredCodexAccount{
		Email: key, Provider: accounts.ProviderCodex, Auth: testCodexAuth(login, "acct-"+key),
	}); err != nil {
		t.Fatal(err)
	}
}

// codexKeys is the box's stored Codex keys, sorted.
func (b *grammarBox) codexKeys(t *testing.T) []string {
	t.Helper()
	stored, err := b.codex.ListStored()
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{}
	for _, account := range stored {
		keys = append(keys, account.Email)
	}
	return keys
}

func (b *grammarBox) seen() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.requests...)
}

func (b *grammarBox) sawMethod(method, path string) bool {
	for _, request := range b.seen() {
		if request == method+" "+path {
			return true
		}
	}
	return false
}

type grammarMachine struct {
	t         *testing.T
	home      string
	claudeLog string
	codexLog  string
	ownerHome string
	boxes     map[string]*grammarBox
	daemon    *grammarBox // stands in for this machine's own daemon
	verified  *[]string
}

// newGrammarMachine builds a sandboxed machine. boxNames become boxes that its
// daemon knows, the first the one that the environment names. With boxes and
// no cloud.json the credential source is Legacy -- the owner's laptop.
func newGrammarMachine(t *testing.T, boxNames ...string) *grammarMachine {
	t.Helper()
	home := sandboxHostConfig(t)
	for _, name := range []string{"SUBROUTER_CODEX_SERVER", "SUBROUTER_SERVER", "SUBROUTER_CODEX_BIN"} {
		t.Setenv(name, "")
	}
	// The Codex launcher and every health probe would otherwise reach the
	// developer's real daemon.
	t.Setenv("SUBROUTER_CODEX_BASE_URL", "http://127.0.0.1:1/v1")

	m := &grammarMachine{
		t:         t,
		home:      home,
		claudeLog: filepath.Join(home, "claude-invocations.log"),
		codexLog:  filepath.Join(home, "codex-invocations.log"),
		ownerHome: os.Getenv("CODEX_HOME"),
		boxes:     map[string]*grammarBox{},
	}
	m.daemon = startGrammarBox(t, "local-daemon")
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", m.daemon.URL)
	m.installStubs(t)

	var verified []string
	m.verified = &verified
	previous := verifyClaudeSetupToken
	// Identity-typed since upstream #574. An empty OrganizationID keeps
	// warnSetupTokenSharesOrganization off the network.
	verifyClaudeSetupToken = func(_ context.Context, _ *http.Client, token string) (agentclaude.TokenIdentity, error) {
		verified = append(verified, token)
		return agentclaude.TokenIdentity{}, nil
	}
	t.Cleanup(func() { verifyClaudeSetupToken = previous })

	if len(boxNames) > 0 {
		for _, name := range boxNames {
			m.boxes[name] = startGrammarBox(t, name)
		}
		m.knowsItsBoxes(t, boxNames...)
		t.Setenv("SUBROUTER_CODEX_SERVER", boxNames[0])
	}
	config, err := cloudModeConfig()
	if err != nil {
		t.Fatal(err)
	}
	want := broker.CredentialSourceLocal
	if len(boxNames) > 0 {
		want = broker.CredentialSourceLegacy
	}
	if got := config.EffectiveCredentialSource(); got != want {
		t.Fatalf("fixture is not the machine it claims to be: credential source = %v, want %v", got, want)
	}
	return m
}

// knowsItsBoxes has the machine's daemon know the boxes of these names.
func (m *grammarMachine) knowsItsBoxes(t *testing.T, names ...string) {
	t.Helper()
	var boxes []config.Box
	for _, name := range names {
		boxes = append(boxes, config.Box{Name: name, Address: m.boxes[name].URL, AdminToken: "t"})
	}
	boxesHere(t, boxes...)
}

func startGrammarBox(t *testing.T, name string) *grammarBox {
	t.Helper()
	box := &grammarBox{name: name, held: map[string]agentclaude.CredentialInfo{},
		codex: accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "box-codex-accounts")}}
	box.Server = httptest.NewServer(http.HandlerFunc(box.serve))
	t.Cleanup(box.Close)
	return box
}

// installStubs puts the fake binaries first on PATH. /usr/bin:/bin follow for
// the shell utilities the scripts use -- which is why security, launchctl and
// open MUST be stubbed here: /usr/bin/security is the real login keychain.
func (m *grammarMachine) installStubs(t *testing.T) {
	t.Helper()
	bin := filepath.Join(m.home, "grammar-bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	authJSON, err := json.Marshal(testCodexAuth("fresh@example.com", "acct_fresh"))
	if err != nil {
		t.Fatal(err)
	}
	authPath := filepath.Join(m.home, "canned-codex-auth.json")
	if err := os.WriteFile(authPath, authJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	stubs := map[string]string{
		// A browser OAuth login writes a REFRESH-token credential, as Claude
		// Code does; setup-token prints a one-year token and writes nothing.
		"claude": "#!/bin/sh\n" +
			"printf '%s|%s\\n' \"$*\" \"$CLAUDE_CONFIG_DIR\" >> '" + m.claudeLog + "'\n" +
			"if [ \"$1\" = auth ] && [ \"$2\" = login ]; then\n" +
			"  if [ \"$3\" = --help ]; then exit 0; fi\n" +
			"  mkdir -p \"$CLAUDE_CONFIG_DIR\"\n" +
			"  printf '{\"claudeAiOauth\":{\"accessToken\":\"sk-ant-oat01-oauth-access\",\"refreshToken\":\"sk-ant-ort01-oauth-refresh\",\"expiresAt\":4102444800000,\"refreshTokenExpiresAt\":" + newLoginEnds + ",\"scopes\":[\"user:inference\",\"user:profile\"]}}' > \"$CLAUDE_CONFIG_DIR/.credentials.json\"\n" +
			"  exit 0\n" +
			"fi\n" +
			"if [ \"$1\" = auth ] && [ \"$2\" = status ]; then\n" +
			"  printf '{\"loggedIn\":true,\"email\":\"" + grammarLoginEmail + "\",\"subscriptionType\":\"max\"}'\n" +
			"  exit 0\n" +
			"fi\n" +
			"if [ \"$1\" = setup-token ]; then\n" +
			"  printf 'Your OAuth token (valid for 1 year):\\n\\n %s\\n' '" + testSetupToken + "'\n" +
			"  exit 0\n" +
			"fi\n" +
			"exit 1\n",
		// `codex login` writes auth.json into whatever CODEX_HOME it is given,
		// as the real CLI does; every run is logged with that CODEX_HOME.
		"codex": "#!/bin/sh\n" +
			"printf '%s|%s\\n' \"$*\" \"$CODEX_HOME\" >> '" + m.codexLog + "'\n" +
			"if [ \"$1\" = login ] && [ \"$2\" != status ] && [ -n \"$CODEX_HOME\" ]; then\n" +
			"  mkdir -p \"$CODEX_HOME\" && cp '" + authPath + "' \"$CODEX_HOME/auth.json\"\n" +
			"fi\n" +
			"exit 0\n",
		"security": "#!/bin/sh\n" +
			"dir=\"$HOME/.grammar-fake-keychain\"\n" +
			"cmd=\"$1\"; [ $# -gt 0 ] && shift\n" +
			"service=\"\"; account=\"\"; password=\"\"\n" +
			"while [ $# -gt 0 ]; do\n" +
			"  case \"$1\" in\n" +
			"    -s) service=\"$2\"; shift 2 ;;\n" +
			"    -a) account=\"$2\"; shift 2 ;;\n" +
			"    -w) if [ \"$cmd\" = add-generic-password ] && [ $# -ge 2 ]; then password=\"$2\"; shift 2; else shift; fi ;;\n" +
			"    *) shift ;;\n" +
			"  esac\n" +
			"done\n" +
			"key=$(printf '%s|%s' \"$service\" \"$account\" | /usr/bin/shasum -a 256 | /usr/bin/cut -c1-64)\n" +
			"case \"$cmd\" in\n" +
			"  find-generic-password) if [ -f \"$dir/$key\" ]; then cat \"$dir/$key\"; echo; exit 0; fi; echo 'could not be found' >&2; exit 44 ;;\n" +
			"  add-generic-password) mkdir -p \"$dir\" && printf '%s' \"$password\" > \"$dir/$key\" ;;\n" +
			"  delete-generic-password) if [ -f \"$dir/$key\" ]; then rm -f \"$dir/$key\"; exit 0; fi; echo 'could not be found'; exit 44 ;;\n" +
			"  *) exit 1 ;;\n" +
			"esac\n",
		"launchctl": "#!/bin/sh\necho 'grammar test: launchctl refused' >&2\nexit 1\n",
		"open":      "#!/bin/sh\necho 'grammar test: open refused' >&2\nexit 1\n",
	}
	for name, script := range stubs {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
}

// run drives runForProgram with stdin at /dev/null and stdout+stderr captured.
func (m *grammarMachine) run(program string, args ...string) (string, error) {
	m.t.Helper()
	capture, err := os.CreateTemp(m.t.TempDir(), "stdio-*")
	if err != nil {
		m.t.Fatal(err)
	}
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		m.t.Fatal(err)
	}
	savedOut, savedErr, savedIn := os.Stdout, os.Stderr, os.Stdin
	os.Stdout, os.Stderr, os.Stdin = capture, capture, devNull
	func() {
		defer func() { os.Stdout, os.Stderr, os.Stdin = savedOut, savedErr, savedIn }()
		err = runForProgram(program, args)
	}()
	_ = capture.Close()
	_ = devNull.Close()
	body, readErr := os.ReadFile(capture.Name())
	if readErr != nil {
		m.t.Fatal(readErr)
	}
	return string(body), err
}

func (m *grammarMachine) claudeInvocations() string {
	body, _ := os.ReadFile(m.claudeLog)
	return string(body)
}

func (m *grammarMachine) codexInvocations() []string {
	body, _ := os.ReadFile(m.codexLog)
	text := strings.TrimSpace(string(body))
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

// addOAuthProfile enrols a refresh-token profile through the CLI itself.
func (m *grammarMachine) addOAuthProfile(name string) {
	m.t.Helper()
	if out, err := m.run("sr", "claude", "addr", name); err != nil {
		m.t.Fatalf("fixture: sr claude addr %s: %v\n%s", name, err, out)
	}
	m.requireRefreshToken(name)
	// The add reads each server for an account of its name (PATCHES 109). A
	// test checks what its own command sends, so the fixture's reads are
	// forgotten.
	for _, box := range m.boxes {
		box.mu.Lock()
		box.requests = nil
		box.mu.Unlock()
	}
}

// addSetupTokenProfile writes a setup-token profile straight into the store, so
// no upload happens on the way in.
func (m *grammarMachine) addSetupTokenProfile(name string) {
	m.t.Helper()
	store := agentclaude.DefaultStore()
	if err := store.ImportProfileCredential(name, agentclaude.SetupTokenCredential(testSetupToken, time.Now())); err != nil {
		m.t.Fatal(err)
	}
}

func (m *grammarMachine) localCredential(name string) (*agentclaude.CredentialInfo, bool) {
	m.t.Helper()
	store := agentclaude.DefaultStore()
	profile, ok := store.FindProfile(name)
	if !ok {
		return nil, false
	}
	credential, err := store.ReadCredential(context.Background(), store.ClaudeConfigDir(profile.Name))
	if err != nil {
		m.t.Fatalf("read local credential %s: %v", name, err)
	}
	return credential, credential != nil
}

func (m *grammarMachine) requireRefreshToken(name string) {
	m.t.Helper()
	credential, ok := m.localCredential(name)
	if !ok || credential.RefreshToken == "" {
		m.t.Fatalf("local profile %q holds no refresh-token credential: %+v", name, credential)
	}
}

func (m *grammarMachine) requireNoLocalProfile(name string) {
	m.t.Helper()
	if _, ok := agentclaude.DefaultStore().FindProfile(name); ok {
		m.t.Fatalf("local profile %q still exists", name)
	}
}

func (m *grammarMachine) requireLocalProfile(name string) {
	m.t.Helper()
	if _, ok := agentclaude.DefaultStore().FindProfile(name); !ok {
		m.t.Fatalf("local profile %q is gone", name)
	}
}

func (m *grammarMachine) requireDaemonUntouched() {
	m.t.Helper()
	if seen := m.daemon.seen(); len(seen) > 0 {
		m.t.Fatalf("a management verb reached this machine's daemon (a launch path ran): %v", seen)
	}
}

// requireRefreshTokenHeldOnce is the invariant itself: a refresh-token
// credential is on this machine OR on a server, never both.
func (m *grammarMachine) requireRefreshTokenHeldOnce(name string) {
	m.t.Helper()
	holders := []string{}
	if credential, ok := m.localCredential(name); ok && credential.RefreshToken != "" {
		holders = append(holders, "this machine")
	}
	for boxName, box := range m.boxes {
		if credential, ok := box.holds(name); ok && credential.RefreshToken != "" {
			holders = append(holders, boxName)
		}
	}
	if len(holders) > 1 {
		m.t.Fatalf("refresh-token credential %q is held in %d places: %v", name, len(holders), holders)
	}
}

// --- Claude: add = setup token, addr/login = OAuth ------------------------------

// `sr claude add <name>` and `sr add claude <name>` mint a one-year setup
// token (upstream #305). Without a box it stays here.
func TestGrammarClaudeAddMintsASetupToken(t *testing.T) {
	for _, args := range [][]string{{"claude", "add", "work"}, {"add", "claude", "work"}} {
		for _, program := range []string{"sr", "subrouter"} {
			t.Run(program+" "+strings.Join(args, " "), func(t *testing.T) {
				m := newGrammarMachine(t)
				out, err := m.run(program, args...)
				if err != nil {
					t.Fatalf("%v: %v\n%s", args, err, out)
				}
				if !strings.Contains(m.claudeInvocations(), "setup-token|") {
					t.Fatalf("no `claude setup-token` ran:\n%s", m.claudeInvocations())
				}
				if strings.Contains(m.claudeInvocations(), "auth login --claudeai") {
					t.Fatalf("an OAuth login ran for a setup-token add:\n%s", m.claudeInvocations())
				}
				credential, ok := m.localCredential("work")
				if !ok || credential.RefreshToken != "" || credential.AccessToken != testSetupToken {
					t.Fatalf("stored credential is not the setup token: %+v", credential)
				}
				if len(*m.verified) != 1 {
					t.Fatalf("the token was not verified before storing: %v", *m.verified)
				}
				m.requireDaemonUntouched()
			})
		}
	}
}

// Every OAuth spelling is the same browser login with a refresh token, and it
// stays on this machine. addr with no name takes the email.
func TestGrammarAddrAndLoginAreTheOAuthLogin(t *testing.T) {
	for _, tc := range []struct {
		program string
		args    []string
		name    string
	}{
		{"sr", []string{"claude", "addr", "work"}, "work"},
		{"sr", []string{"addr", "claude", "work"}, "work"},
		{"subrouter", []string{"addr", "claude", "work"}, "work"},
		{"sr", []string{"claude", "login", "work"}, "work"},
		{"sr", []string{"add", "claude", "work", "--oauth"}, "work"},
		{"sr", []string{"claude", "add", "--oauth", "work"}, "work"},
		{"sr", []string{"claude", "addr"}, grammarLoginEmail},
		{"sr", []string{"claude", "login"}, grammarLoginEmail},
		// It takes no setup token, and says so before a browser opens.
		{"sr", []string{"claude", "addr", "work", "--setup-token"}, ""},
		{"sr", []string{"claude", "login", "work", "--token", testSetupToken}, ""},
	} {
		t.Run(tc.program+" "+strings.Join(tc.args, " "), func(t *testing.T) {
			m := newGrammarMachine(t)
			out, err := m.run(tc.program, tc.args...)
			if tc.name == "" {
				if err == nil || !strings.Contains(err.Error(), "sr claude add") || m.claudeInvocations() != "" {
					t.Fatalf("%v, and claude ran as %q", err, m.claudeInvocations())
				}
				return
			}
			if err != nil {
				t.Fatalf("%v: %v\n%s", tc.args, err, out)
			}
			if !strings.Contains(m.claudeInvocations(), "auth login --claudeai|") {
				t.Fatalf("no browser OAuth login ran:\n%s", m.claudeInvocations())
			}
			if strings.Contains(m.claudeInvocations(), "setup-token") {
				t.Fatalf("an OAuth spelling minted a setup token:\n%s", m.claudeInvocations())
			}
			m.requireRefreshToken(tc.name)
			m.requireDaemonUntouched()
		})
	}
}

// --- The invariant: a refresh-token credential is never left in two places ----

// On the owner's laptop (a default box, Legacy source) every OAuth
// spelling stays on this machine when no server holds its name: upstream
// copied the new profile to the server afterwards. The box may only be read
// for the name (PATCHES 109), and nothing may print about an upload.
func TestGrammarOAuthAddNeverCopiesToTheServer(t *testing.T) {
	for _, args := range [][]string{
		{"claude", "addr", "work"},
		{"addr", "claude", "work"},
		{"claude", "login", "work"},
		{"add", "claude", "work", "--oauth"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			m := newGrammarMachine(t, "home")
			out, err := m.run("sr", args...)
			if err != nil {
				t.Fatalf("%v: %v\n%s", args, err, out)
			}
			m.requireRefreshToken("work")
			for _, request := range m.boxes["home"].seen() {
				if request != http.MethodGet+" /_subrouter/usage-status" {
					t.Fatalf("an OAuth add sent the server more than a read: %v\n%s", m.boxes["home"].seen(), out)
				}
			}
			if strings.Contains(strings.ToLower(out), "upload") {
				t.Fatalf("an OAuth add attempted an upload:\n%s", out)
			}
			if !strings.Contains(out, "sr claude move work") {
				t.Fatalf("the OAuth add does not name the move:\n%s", out)
			}
			m.requireRefreshTokenHeldOnce("work")
			m.requireDaemonUntouched()
		})
	}
}

// A setup token cannot race, so upstream's copy to the selected server stays:
// the box holds it AND this machine keeps it.
func TestGrammarSetupTokenAddCopiesToTheSelectedServer(t *testing.T) {
	for _, args := range [][]string{{"claude", "add", "work"}, {"add", "claude", "work"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			m := newGrammarMachine(t, "home")
			out, err := m.run("sr", args...)
			if err != nil {
				t.Fatalf("%v: %v\n%s", args, err, out)
			}
			held, ok := m.boxes["home"].holds("work")
			if !ok || held.AccessToken != testSetupToken || held.RefreshToken != "" {
				t.Fatalf("the server does not hold the setup token: %+v (found=%v)\n%s", held, ok, out)
			}
			m.requireLocalProfile("work")
		})
	}
}

// `sr claude push` on a refresh-token profile is a MOVE: the server gets it,
// this machine drops it, and the command says why first.
func TestGrammarPushMovesARefreshTokenProfile(t *testing.T) {
	for name, typed := range map[string]string{"work": "work", "workhorse": "horse"} { // a part of one name is enough
		m := newGrammarMachine(t, "home")
		m.addOAuthProfile(name)
		out, err := m.run("sr", "claude", "push", typed)
		if err != nil {
			t.Fatalf("push %s: %v\n%s", typed, err, out)
		}
		if held, ok := m.boxes["home"].holds(name); !ok || held.RefreshToken == "" {
			t.Fatalf("the server did not receive the refresh-token credential:\n%s", out)
		}
		m.requireNoLocalProfile(name)
		if !strings.Contains(out, "MOVES") || !strings.Contains(out, "refresh token") {
			t.Fatalf("push did not say it moves the profile and why:\n%s", out)
		}
		m.requireRefreshTokenHeldOnce(name)
	}
}

// `--copy` is refused for a refresh-token profile, before anything is sent.
func TestGrammarPushCopyRefusesARefreshTokenProfile(t *testing.T) {
	m := newGrammarMachine(t, "home")
	m.addOAuthProfile("work")
	_, err := m.run("sr", "claude", "push", "work", "--copy")
	if err == nil || !strings.Contains(err.Error(), "refusing to copy") || !strings.Contains(err.Error(), "sr claude move work") {
		t.Fatalf("push --copy of a refresh token: %v", err)
	}
	if m.boxes["home"].sawMethod(http.MethodPost, serverAccountImportPath) {
		t.Fatal("a refused copy was uploaded anyway")
	}
	m.requireRefreshToken("work")
	m.requireRefreshTokenHeldOnce("work")
}

// `sr claude move <name> [<server>]`: upload, verify, drop the local copy --
// to the server NAMED, not the default.
func TestGrammarMoveHandsTheCredentialOver(t *testing.T) {
	for _, tc := range []struct {
		args []string
		to   string
	}{
		{[]string{"claude", "move", "work"}, "home"},
		{[]string{"claude", "move", "work", "box2"}, "box2"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			m := newGrammarMachine(t, "home", "box2")
			m.addOAuthProfile("work")
			out, err := m.run("sr", tc.args...)
			if err != nil {
				t.Fatalf("move: %v\n%s", err, out)
			}
			for name, box := range m.boxes {
				_, ok := box.holds("work")
				if ok != (name == tc.to) {
					t.Fatalf("server %s holds=%v; the move was aimed at %s\n%s", name, ok, tc.to, out)
				}
			}
			if !m.boxes[tc.to].sawMethod(http.MethodGet, "/_subrouter/usage-status") {
				t.Fatal("the move removed the local copy without asking the server whether it can use it")
			}
			m.requireNoLocalProfile("work")
			m.requireRefreshTokenHeldOnce("work")
			m.requireDaemonUntouched()
		})
	}
}

// Every failure keeps the local profile and says so.
func TestGrammarMoveKeepsTheLocalCopyOnEveryFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		breakBox func(*grammarBox)
		want     string
	}{
		{"upload refused", func(b *grammarBox) { b.failImport = true }, "local copy KEPT"},
		{"server cannot use it", func(b *grammarBox) { b.unusable = true }, "cannot use it -- local copy KEPT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newGrammarMachine(t, "home")
			m.addOAuthProfile("work")
			tc.breakBox(m.boxes["home"])
			_, err := m.run("sr", "claude", "move", "work")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("move with %s: %v", tc.name, err)
			}
			m.requireRefreshToken("work")
		})
	}
}

// --- rename / remove --server ----------------------------------------------------

func TestGrammarClaudeRenameRelabelsLocallyAndChecksServers(t *testing.T) {
	m := newGrammarMachine(t, "home")
	m.addOAuthProfile("old")
	out, err := m.run("sr", "claude", "rename", "old", "new")
	if err != nil {
		t.Fatalf("rename: %v\n%s", err, out)
	}
	m.requireNoLocalProfile("old")
	m.requireRefreshToken("new")
	if !m.boxes["home"].sawMethod(http.MethodGet, "/_subrouter/usage-status") {
		t.Fatal("rename did not check the server for a clash")
	}

	// A server already holding the new name is a refusal.
	m.boxes["home"].plant("taken")
	if _, err := m.run("sr", "claude", "rename", "new", "taken"); err == nil || !strings.Contains(err.Error(), "already holds") {
		t.Fatalf("a clash with the server was not refused: %v", err)
	}
	m.requireLocalProfile("new")
}

// --- PATCHES 17: a machine without a box is told of none -----------------------

func TestGrammarOfAMachineWithoutABox(t *testing.T) {
	m := newGrammarMachine(t)
	m.addOAuthProfile("work")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"claude", "move", "work"}, "this machine knows no box, so `sr claude move work` has nowhere to send it"},
		{[]string{"claude", "push", "work"}, "this machine knows no box, so `sr claude push work` has nowhere to send it"},
		{[]string{"claude", "push", "work", "home"}, `there is no box "home": this machine knows none`},
		{[]string{"claude", "remove", "work", "--server", "home"}, `there is no box "home": this machine knows none`},
		{[]string{"claude", "add", "work", "--server", "home"}, `unknown option "--server"`},
		// The usage line of `sr claude remove` names no --server.
		{[]string{"claude", "remove"}, "usage: sr claude remove <account>"},
		{[]string{"claude", "remove", "work", "--bogus"}, `unknown option "--bogus"`},
	} {
		_, err := m.run("sr", tc.args...)
		if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("%v: %v", tc.args, err)
			continue
		}
		// The whole answer, not only its first line: a usage line printed
		// under an error teaches just as much. Whole words, so the help's
		// "remove" is not read as "move".
		if named := regexp.MustCompile(`(^|[^a-z])(server|remote|tenant|cmux|move)([^a-z]|$)`).FindString(strings.Replace(strings.ToLower(err.Error()), tc.want, "", 1)); named != "" {
			t.Errorf("%v named a box via %q: %v", tc.args, named, err)
		}
	}
	m.requireRefreshToken("work")
	if out, err := m.run("sr", "claude", "rename", "work", "renamed"); err != nil {
		t.Fatalf("rename: %v\n%s", err, out)
	}
}

// --- Codex: upstream's isolated model ---------------------------------------------

// `sr codex login|logout` are the REAL Codex CLI against the owner's own
// CODEX_HOME -- the human's personal login -- and never touch the pool.
func TestGrammarCodexLoginAndLogoutReachTheRealCodexCLI(t *testing.T) {
	for _, program := range []string{"sr", "subrouter"} {
		for _, verb := range []string{"login", "logout", "completion"} {
			t.Run(program+" codex "+verb, func(t *testing.T) {
				m := newGrammarMachine(t, "home")
				out, err := m.run(program, "codex", verb)
				if err != nil {
					t.Fatalf("%s codex %s: %v\n%s", program, verb, err, out)
				}
				runs := m.codexInvocations()
				if len(runs) != 1 || runs[0] != verb+"|"+m.ownerHome {
					t.Fatalf("codex ran as %v; want exactly `%s` against the owner's CODEX_HOME %s", runs, verb, m.ownerHome)
				}
				stored, err := accounts.DefaultCodexStore().ListStored()
				if err != nil {
					t.Fatal(err)
				}
				if len(stored) != 0 {
					t.Fatalf("`codex %s` changed the pool: %+v", verb, stored)
				}
				if seen := m.boxes["home"].seen(); len(seen) > 0 {
					t.Fatalf("`codex %s` reached the server: %v", verb, seen)
				}
			})
		}
	}
}

// `sr codex add` / `sr add codex` join the pool through an isolated login: a
// throwaway CODEX_HOME, never the owner's. Every Codex add is that one browser
// OAuth login, so the `addr` spellings are the same command (PATCHES §136).
func TestGrammarCodexAddIsTheIsolatedPoolLogin(t *testing.T) {
	for _, program := range []string{"sr", "subrouter"} {
		for _, args := range [][]string{
			{"codex", "add"}, {"add", "codex"}, {"add", "codex", "--device-auth"},
			{"codex", "addr"}, {"addr", "codex"}, {"addr", "OpenAI"}, {"addr", "chatgpt", "--device-auth"},
		} {
			t.Run(program+" "+strings.Join(args, " "), func(t *testing.T) {
				m := newGrammarMachine(t)
				out, err := m.run(program, args...)
				if err != nil {
					t.Fatalf("%v: %v\n%s", args, err, out)
				}
				runs := m.codexInvocations()
				if len(runs) != 1 || !strings.HasPrefix(runs[0], "login") {
					t.Fatalf("codex ran as %v, want one login", runs)
				}
				home := strings.SplitN(runs[0], "|", 2)[1]
				if home == m.ownerHome || !strings.Contains(home, "sr-hosted-codex-") {
					t.Fatalf("the pool login ran under CODEX_HOME=%q, not a throwaway", home)
				}
				stored, found, err := accounts.DefaultCodexStore().FindStored("fresh@example.com")
				if err != nil || !found || stored.OAuthCredentialOrigin != accounts.CodexOAuthOriginIsolatedServerLogin {
					t.Fatalf("the isolated login did not join the pool: found=%v err=%v %+v", found, err, stored)
				}
				if _, err := os.Stat(filepath.Join(m.ownerHome, "auth.json")); !os.IsNotExist(err) {
					t.Fatalf("the owner's ~/.codex/auth.json was written: %v", err)
				}
			})
		}
	}
}

// The email pins who signs in: it is looked at before a browser opens, and against the signed-in account before anything is stored.
// It stands alone, as every sr claude command takes its account, or after --email. The owner typed `sr codex add <email>` on
// 2026-12-19 and was told that the spelling was retired.
func TestGrammarCodexAddEmailPin(t *testing.T) {
	for _, tc := range []struct {
		args    string
		refused string // "" for an add that goes through
		login   bool   // whether Codex opens its login first
	}{
		{"codex add fresh@example.com", "", true},
		{"add codex fresh@example.com", "", true},
		{"addr codex Fresh@Example.com", "", true},
		{"codex add --device-auth fresh@example.com", "", true},
		{"codex add fresh@example.com --email fresh@example.com", "", true},
		{"codex addr --email fresh@example.com", "", true},
		{"add codex --email=fresh@example.com", "", true},
		{"codex add other@example.com", "logged in as fresh@example.com, expected other@example.com; no account was added", true},
		{"codex add --email other@example.com", "expected other@example.com", true},
		{"codex add a@example.com --email b@example.com", "a@example.com and b@example.com", false},
		{"codex add a@example.com b@example.com", "a@example.com and b@example.com", false},
		{"codex add work", `"work" is not an email`, false},
		{"codex add --email", "--email needs an address", false},
		{"codex add --bogus", "--bogus", false},
	} {
		t.Run(tc.args, func(t *testing.T) {
			m := newGrammarMachine(t)
			out, err := m.run("sr", strings.Fields(tc.args)...)
			if tc.refused == "" && err != nil || tc.refused != "" && (err == nil || !strings.Contains(err.Error(), tc.refused)) {
				t.Fatalf("%v, want %q\n%s", err, tc.refused, out)
			}
			if runs := m.codexInvocations(); (len(runs) == 1 && strings.HasPrefix(runs[0], "login")) != tc.login || len(runs) > 1 {
				t.Errorf("Codex ran as %v", runs)
			}
			stored, found, err := accounts.DefaultCodexStore().FindStored("fresh@example.com")
			if err != nil || found != (tc.refused == "") || found && stored.OAuthCredentialOrigin != accounts.CodexOAuthOriginIsolatedServerLogin {
				t.Errorf("stored: %t, %v, %+v", found, err, stored)
			}
		})
	}
}

// The pin is exact (PATCHES §136). `--email sh@example.com` was satisfied by a
// stored fresh@example.com, of which it is a substring, when the browser signed
// in as that account. A record stored here still satisfies the pin when its
// login email is exactly the pin and the login is its owner: an account whose
// email changed since it was stored.
func TestGrammarCodexAddPinIsExact(t *testing.T) {
	m := newGrammarMachine(t)
	m.plantCodexAccount("fresh@example.com")
	_, err := m.run("sr", "codex", "add", "--email", "sh@example.com")
	if err == nil || !strings.Contains(err.Error(), "logged in as fresh@example.com, expected sh@example.com") {
		t.Fatalf("a pin that is a fragment of the signed-in account was not refused: %v", err)
	}
	stored, found, err := accounts.DefaultCodexStore().FindStored("fresh@example.com")
	if err != nil || !found || stored.OAuthCredentialOrigin != "" {
		t.Fatalf("the refused login replaced the stored record: found=%v err=%v origin=%q", found, err, stored.OAuthCredentialOrigin)
	}

	m = newGrammarMachine(t)
	renamed := testCodexAuth("fresh@example.com", "acct_fresh")
	renamed.Tokens.IDToken = testJWT(map[string]any{
		"exp":                         time.Now().Add(time.Hour).Unix(),
		"email":                       "old@example.com",
		"https://api.openai.com/auth": map[string]any{"chatgpt_user_id": "user:fresh@example.com", "chatgpt_account_id": "acct_fresh"},
	})
	if err := accounts.DefaultCodexStore().SaveStored(accounts.StoredCodexAccount{
		Email: "old@example.com", AddedAt: time.Now().UTC().Format(time.RFC3339), Auth: renamed,
	}); err != nil {
		t.Fatal(err)
	}
	if out, err := m.run("sr", "codex", "add", "--email", "old@example.com"); err != nil {
		t.Fatalf("the stored account's own email no longer pins its owner: %v\n%s", err, out)
	}
	if _, err := m.run("sr", "codex", "add", "--email", "ld@example.com"); err == nil || !strings.Contains(err.Error(), "expected ld@example.com") {
		t.Fatalf("a fragment of the stored account's email pinned its owner: %v", err)
	}
}

// plantCodexAccount stores a Codex pool account with no CLI run.
func (m *grammarMachine) plantCodexAccount(email string) {
	m.t.Helper()
	if err := accounts.DefaultCodexStore().SaveStored(accounts.StoredCodexAccount{
		Email: email, AddedAt: time.Now().UTC().Format(time.RFC3339),
		Auth: testCodexAuth(email, "acct_"+strings.SplitN(email, "@", 2)[0]),
	}); err != nil {
		m.t.Fatal(err)
	}
}

func (m *grammarMachine) holdsCodexAccount(email string) bool {
	m.t.Helper()
	stored, err := accounts.DefaultCodexStore().ListStored()
	if err != nil {
		m.t.Fatal(err)
	}
	for _, account := range stored {
		if account.Email == email {
			return true
		}
	}
	return false
}

// The Grok login may have the address of a Codex account. Whoever says codex does not mean it.
func TestGrammarCodexRemoveLeavesTheGrokLogin(t *testing.T) {
	for _, args := range [][]string{{"codex", "remove", "alice@example.com"}, {"rm", "chatgpt", "alice@example.com"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			m := newGrammarMachine(t)
			m.plantCodexAccount("alice@example.com")
			m.plantCodexAccount("bob@example.com")
			grok := agentgrok.DefaultStore()
			if _, err := grok.SaveCredential(agentgrok.CredentialInfo{AccessToken: "a", RefreshToken: "r", Email: "alice@example.com", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
				t.Fatal(err)
			}
			if out, err := m.run("sr", args...); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if _, still, err := grok.ReadLocalCredential(time.Now()); err != nil || !still {
				t.Fatalf("the Grok login went too: %v", err)
			}
			if m.holdsCodexAccount("alice@example.com") || !m.holdsCodexAccount("bob@example.com") {
				t.Fatal("removed the wrong account")
			}
		})
	}
}

// A word that reads as an account command but is neither a Codex account
// command nor one the real Codex CLI knows is not handed to Codex as its
// prompt: one line says so and how to send it anyway, and nothing starts
// (PATCHES §136).
func TestGrammarCodexAccountWordWithNoCodexMeaningStartsNothing(t *testing.T) {
	for _, boxes := range [][]string{nil, {"home"}} {
		t.Run(fmt.Sprintf("boxes=%q", boxes), func(t *testing.T) {
			m := newGrammarMachine(t, boxes...)
			for _, args := range [][]string{{"codex", "move", "work"}, {"codex", "rename", "a", "b"}, {"codex", "push"},
				{"codex", "upload", "work"}, {"codex", "env"}, {"codex", "Move"}} {
				if _, err := m.run("sr", args...); err == nil || !strings.HasSuffix(err.Error(), "as a prompt: sr codex -- "+args[1]) {
					t.Errorf("sr %s: %v", strings.Join(args, " "), err)
				}
			}
			if runs := m.codexInvocations(); len(runs) > 0 {
				t.Fatalf("the real Codex CLI ran: %v", runs)
			}
			m.requireDaemonUntouched()
			for _, box := range m.boxes {
				if seen := box.seen(); len(seen) > 0 {
					t.Fatalf("reached the server: %v", seen)
				}
			}
		})
	}

	// The way it names does send the word as the prompt.
	t.Run("sr codex -- move", func(t *testing.T) {
		m := newGrammarMachine(t)
		if out, err := m.run("sr", "codex", "--", "move"); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		runs := m.codexInvocations()
		if len(runs) != 1 || !strings.HasSuffix(strings.SplitN(runs[0], "|", 2)[0], " -- move") {
			t.Fatalf("Codex ran as %v; want one launch with the prompt after --", runs)
		}
	})
}

// `sr remove claude work` is `sr claude remove work`. Read bare, it took
// "claude" for a Codex account selector, matched it as a substring of a Codex
// login and removed that unrelated record, leaving the profile (PATCHES §136).
func TestGrammarVerbFirstClaudeRemoveRemovesTheClaudeProfile(t *testing.T) {
	for _, args := range [][]string{{"remove", "claude", "work"}, {"rm", "Anthropic", "work"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			m := newGrammarMachine(t)
			m.addOAuthProfile("work")
			m.plantCodexAccount("claudette@example.com")
			if out, err := m.run("sr", args...); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if !m.holdsCodexAccount("claudette@example.com") {
				t.Fatal("removed an unrelated Codex account whose login contains the provider word")
			}
			m.requireNoLocalProfile("work")
			if runs := m.codexInvocations(); len(runs) > 0 {
				t.Fatalf("an account verb started the real Codex CLI: %v", runs)
			}
		})
	}
}

// `sr login` is the cmux.com sign-in and takes no account; `sr login claude
// main` used to start that sign-in silently. Driven through srRunner.run with a
// transport that refuses every host, so a regression cannot reach cmux.com.
func TestGrammarLoginTakesNoAccount(t *testing.T) {
	sandboxHostConfig(t)
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	runner := srRunner{
		program: "sr", in: strings.NewReader(""), out: &strings.Builder{}, errOut: &strings.Builder{},
		client: &http.Client{Transport: boxOnlyTransport{t: t, allowed: map[string]bool{}}.pinnable()},
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"login", "claude", "main"}, "sr claude login main"},
		{[]string{"login", "codex"}, "sr codex add"},
		{[]string{"login", "codex", "a@example.com"}, "to sign in an account use `sr codex add a@example.com`"},
		{[]string{"login", "--no-browser", "stray"}, "unexpected arguments: stray"},
	} {
		if err := runner.run(context.Background(), tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: %v, want %q", tc.args, err, tc.want)
		}
	}
}

// `sr logout` revokes this machine's cmux.com session and takes no account, as
// `sr login` signs it in and takes none (PATCHES §19). It used to ignore its
// arguments, so `sr logout codex` revoked the cmux.com session and rewrote
// cloud.json when the operator meant their own Codex CLI (PATCHES §136).
func TestGrammarLogoutTakesNoAccount(t *testing.T) {
	m := newGrammarMachine(t, "home")
	path, err := broker.DefaultConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := broker.SaveConfig(path, broker.Config{CredentialSource: broker.CredentialSourceLocal}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		program string
		args    []string
		want    string
	}{
		{"sr", []string{"logout", "codex"}, "Did you mean: sr codex logout"},
		{"subrouter", []string{"logout", "OpenAI"}, "Did you mean: subrouter codex logout"},
		{"sr", []string{"logout", "claude", "work"}, `takes no "claude"`},
		{"sr", []string{"logout", ""}, `takes no ""`},
	} {
		out, err := m.run(tc.program, tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s %s: %v\n%s\nwant %q", tc.program, strings.Join(tc.args, " "), err, out, tc.want)
		}
		if strings.Contains(out, "Logged out") {
			t.Errorf("%s %s logged this machine out:\n%s", tc.program, strings.Join(tc.args, " "), out)
		}
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
		t.Fatalf("a refused logout rewrote cloud.json (%v):\n%s", err, after)
	}
	if runs := m.codexInvocations(); len(runs) > 0 {
		t.Fatalf("a refused logout ran the real Codex CLI: %v", runs)
	}
}

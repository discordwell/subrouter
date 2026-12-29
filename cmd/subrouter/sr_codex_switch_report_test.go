package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

// The daemon refuses a login that ~/.codex holds too, and one from there, so a switch, an import and an add each change which
// accounts the pool has. The command says so of each account that left, once and with the add that gives the pool a login of its own,
// and an add of one that comes back by it, and of no other (PATCHES §136). What is so is asked of the daemon, before and after.
func TestACodexCommandSaysWhatItDidToThePool(t *testing.T) {
	const alice, bob = "alice@example.com", "bob@example.com"
	for _, command := range []string{"switch " + bob, "pick", "", "import", "codex add " + bob} {
		for _, origin := range []accounts.CodexOAuthCredentialOrigin{accounts.CodexOAuthOriginIsolatedServerLogin, accounts.CodexOAuthOriginInteractiveImport, ""} {
			for _, inCodex := range []string{"nothing", alice, bob, "the pool's login of " + alice, "the pool's login of " + bob} {
				if nobodys := inCodex == "nothing"; command == "import" && nobodys || (command == "pick" || command == "") && (!nobodys || origin == "") {
					continue
				}
				t.Run(strings.Join([]string{"sr " + command, string(origin), "codex has " + inCodex}, ", "), func(t *testing.T) {
					store := newCodexSwitchMachine(t)
					login := func(email, chain string, lasts time.Duration) accounts.CodexAuthFile {
						auth := testCodexAuthExpiring(email, "acct_"+email[:3], lasts)
						auth.Tokens.RefreshToken = chain + email
						return auth
					}
					keys := map[string]string{}
					for email, from := range map[string]accounts.CodexOAuthCredentialOrigin{alice: accounts.CodexOAuthOriginIsolatedServerLogin, bob: origin} {
						auth := login(email, "pool-", 2*time.Hour)
						keys[email], _ = accounts.CodexOAuthIdentifier(auth)
						saveCodexRecord(t, store, keys[email], from, auth)
					}
					switch inCodex {
					case "nothing":
					case alice, bob:
						writeActiveCodex(t, login(inCodex, "own-", 3*time.Hour))
					case "the pool's login of " + alice: // and Codex has renewed it
						writeActiveCodex(t, login(alice, "pool-", 3*time.Hour))
					default: // it runs out sooner, so the switch keeps the pool's copy at first
						writeActiveCodex(t, login(bob, "pool-", time.Hour))
					}
					serves := func(email string) bool {
						page, _, err := fetchLocalDaemonUsage(srRunner{}, t.Context())
						if err != nil {
							t.Fatal(err)
						}
						return slices.ContainsFunc(page, func(row proxy.AccountUsageStatus) bool { return row.ID == keys[email] && row.Error == "" })
					}
					before, own := map[string]bool{alice: serves(alice), bob: serves(bob)}, codexFile(t)

					out, err := runCodexSwitch(store, "sr", "1\n", login(bob, "new-", 4*time.Hour), strings.Fields(command)...)
					if err != nil {
						t.Fatalf("%v\n%s", err, out)
					}
					for email, was := range before {
						said := 0
						for line := range strings.Lines(out) {
							if strings.Contains(line, "no longer serves") && strings.HasPrefix(line, email) && strings.HasSuffix(line, "sr codex add "+email+"\n") {
								said++
							}
						}
						if left := was && !serves(email); left != (said == 1) || said > 1 {
							t.Errorf("%s left the pool: %v, and that is said %d times:\n%s", email, left, said, out)
						}
						if strings.Contains(out, keys[email]) {
							t.Errorf("it names the key under which %s is stored:\n%s", email, out)
						}
					}
					switch command {
					case "codex add " + bob:
						if came := !before[bob]; !serves(bob) || came != strings.Contains(out, "now it is") || !bytes.Equal(own, codexFile(t)) {
							t.Errorf("an add leaves ~/.codex alone, and %s came back to the pool: %v. It says\n%s", bob, came, out)
						}
					case "import": // the pool never serves it, and whoever ran this may have meant it to
						if whose := inCodex[strings.LastIndex(inCodex, " ")+1:]; serves(whose) || !strings.Contains(out, "sr codex add "+whose+"\n") {
							t.Errorf("it does not say how the pool gets a login of %s:\n%s", whose, out)
						}
					case "switch " + bob:
						active, _, _ := accounts.ReadActiveCodexAuth()
						if now, _ := accounts.CodexOAuthIdentifier(active); serves(bob) || now != keys[bob] {
							t.Errorf("~/.codex has not got the login of %s:\n%s", bob, out)
						}
					}
				})
			}
		}
	}
}

// Another provider's key would land in ~/.codex as one of OpenAI. It is refused before the switch copies ~/.codex over a pool login.
func TestCodexSwitchRefusesAnotherProvidersAPIKey(t *testing.T) {
	store := newCodexSwitchMachine(t)
	if _, _, err := store.AddProviderAPIKey(accounts.ProviderOpenRouter, "work", "sk-or-v1-test"); err != nil {
		t.Fatal(err)
	}
	pool := testCodexAuth("alice@example.com", "acct_alice")
	saveCodexRecord(t, store, "alice@example.com", accounts.CodexOAuthOriginIsolatedServerLogin, pool)
	own := testCodexAuth("alice@example.com", "acct_alice")
	own.Tokens.RefreshToken = "own-chain"
	writeActiveCodex(t, own)
	before := codexFile(t)
	out, err := runCodexSwitch(store, "sr", "", accounts.CodexAuthFile{}, "switch", "work")
	record, _, _ := store.FindStored("alice@example.com")
	if err == nil || !bytes.Equal(before, codexFile(t)) || record.Auth.Tokens.RefreshToken != pool.Tokens.RefreshToken {
		t.Fatalf("%v, the pool has %q, and ~/.codex has\n%s\n%s", err, record.Auth.Tokens.RefreshToken, codexFile(t), out)
	}
}

// An add for a box says "again" when the box had the account. Its answer to the import does not say so, so its list is asked before.
func TestCodexReloginOnAServerSaysSignedInAgain(t *testing.T) {
	login := testCodexAuthOnPlan("fresh@example.com", "acct_fresh", "plus")
	key, _ := accounts.CodexOAuthIdentifier(login)
	for name, c := range map[string]struct {
		held  proxy.AccountStatus
		again bool
	}{
		"under its key":           {proxy.AccountStatus{ID: key, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Email: "fresh@example.com"}, true},
		"under its address":       {proxy.AccountStatus{ID: "fresh@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth}, true},
		"an API key of that name": {proxy.AccountStatus{ID: "fresh@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey}, false},
		"another account":         {proxy.AccountStatus{ID: "other@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth}, false},
		"a list that is refused":  {listForbidden, false},
	} {
		runner, out := newCodexHoldingServer(t, login, []proxy.AccountStatus{c.held})
		if err := runner.run(t.Context(), []string{"codex", "add"}); err != nil || strings.Contains(out.String(), "again") != c.again || !strings.Contains(out.String(), "server home") {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
}

// newCodexSwitchMachine sandboxes HOME, CODEX_HOME and the tools a switch
// syncs, and returns the pool store.
func newCodexSwitchMachine(t *testing.T) accounts.CodexStore {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, ".pi", "agent"))
	store := accounts.DefaultCodexStore()
	daemonOf(t, store, func(*http.Request) (*http.Response, error) { return usageResponse(1), nil })
	return store
}

func saveCodexRecord(t *testing.T, store accounts.CodexStore, key string, origin accounts.CodexOAuthCredentialOrigin, auth accounts.CodexAuthFile) {
	t.Helper()
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email: key, AddedAt: time.Now().UTC().Format(time.RFC3339),
		OAuthCredentialOrigin: origin, Auth: auth,
	}); err != nil {
		t.Fatal(err)
	}
}

func writeActiveCodex(t *testing.T, auth accounts.CodexAuthFile) {
	t.Helper()
	if err := accounts.WriteActiveCodexAuth(auth); err != nil {
		t.Fatal(err)
	}
}

func codexFile(t *testing.T) []byte {
	t.Helper()
	body, err := os.ReadFile(accounts.DefaultCodexAuthPath())
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return body
}

// runCodexSwitch runs a command through srRunner.run with in as the picker's
// answer and login as what a sign-in brings, beside a daemon that says every
// account is fresh, so pick and the picker have a row to take.
func runCodexSwitch(store accounts.CodexStore, program, in string, login accounts.CodexAuthFile, args ...string) (string, error) {
	var out bytes.Buffer
	runner := srRunner{
		program: program, store: store, in: strings.NewReader(in), out: &out, errOut: &out, cmd: &recordingSRCommandRunner{loginAuth: login},
		client: &http.Client{Transport: srRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return usageResponse(1), nil
		})},
	}
	err := runner.run(context.Background(), args)
	return out.String(), err
}

func testCodexAuthExpiring(email, accountID string, in time.Duration) accounts.CodexAuthFile {
	auth := testCodexAuth(email, accountID)
	auth.Tokens.AccessToken = testJWT(map[string]any{
		"exp": time.Now().Add(in).Unix(),
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": accountID, "chatgpt_user_id": "user:" + email,
		},
		"https://api.openai.com/profile": map[string]any{"email": email},
	})
	return auth
}

// cannedCodexLogin is the credential the stub `codex login` writes.
func (m *grammarMachine) cannedCodexLogin(auth accounts.CodexAuthFile) {
	m.t.Helper()
	body, err := json.Marshal(auth)
	if err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.home, "canned-codex-auth.json"), body, 0o600); err != nil {
		m.t.Fatal(err)
	}
}

// testCodexAuthOnPlan is testCodexAuth whose ID token carries a plan claim.
func testCodexAuthOnPlan(email, accountID, plan string) accounts.CodexAuthFile {
	auth := testCodexAuth(email, accountID)
	auth.Tokens.IDToken = testJWT(map[string]any{
		"exp":   time.Now().Add(time.Hour).Unix(),
		"email": email,
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_user_id": "user:" + email, "chatgpt_account_id": accountID, "chatgpt_plan_type": plan,
		},
	})
	return auth
}

// listForbidden makes newCodexHoldingServer refuse its account list, as a
// server does to a token that may import but not list.
var listForbidden = proxy.AccountStatus{ID: "list-forbidden"}

// newCodexHoldingServer is a machine whose default server home lists
// held as its accounts and takes any import, and whose `codex login` signs in
// with login. This machine's pool holds login's account too.
func newCodexHoldingServer(t *testing.T, login accounts.CodexAuthFile, held []proxy.AccountStatus) (srRunner, *bytes.Buffer) {
	t.Helper()
	sandboxHostConfig(t)
	store := accounts.DefaultCodexStore()
	saveCodexRecord(t, store, "fresh@example.com", "", testCodexAuth("fresh@example.com", "acct_local"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.URL.Path == serverAccountImportPath:
			_, _ = io.WriteString(w, `{"ok":true}`)
		case req.URL.Path != "/_subrouter/accounts" || req.Method != http.MethodGet:
			http.Error(w, "unexpected path", http.StatusNotFound)
		case len(held) == 1 && held[0].ID == listForbidden.ID:
			http.Error(w, "forbidden", http.StatusForbidden)
		default:
			_ = json.NewEncoder(w).Encode(append([]proxy.AccountStatus{}, held...))
		}
	}))
	t.Cleanup(server.Close)
	boxesHere(t, config.Box{Name: "home", Address: server.URL, AdminToken: "t"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "home")
	var out bytes.Buffer
	return srRunner{
		program: "sr", store: store, in: strings.NewReader(""), out: &out, errOut: &out,
		cmd: &recordingSRCommandRunner{loginAuth: login}, client: server.Client(),
	}, &out
}

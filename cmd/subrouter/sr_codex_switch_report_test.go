package main

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agents/opencode"
	"github.com/discordwell/subrouter/internal/agents/pi"
)

// A switch says what it cost (PATCHES §136). Exporting a pool account to
// ~/.codex takes it out of serving (owner decision 1 keeps that), and the
// switch's pre-sync can overwrite a second pool record with ~/.codex's own
// login. Each record that served before and does not now gets one line, by its
// label, with the add that gives the pool its own login again. It used to say
// only "Switched to <account>".
func TestCodexSwitchSaysWhichAccountsLeftThePool(t *testing.T) {
	isolated := accounts.CodexOAuthOriginIsolatedServerLogin
	for _, tc := range []struct {
		name string
		// pool is each stored record's origin; ~/.codex holds codexHolds's
		// own chain, separate from its pool chain, when set.
		pool       map[string]accounts.CodexOAuthCredentialOrigin
		codexHolds string
		want       []string
		never      []string
	}{
		{
			name: "isolated login",
			pool: map[string]accounts.CodexOAuthCredentialOrigin{"bob@example.com": isolated},
			want: []string{"bob@example.com is now your own Codex login (~/.codex), so the pool no longer serves it. To give the pool its own login for it: sr codex add bob@example.com\n"},
		},
		{
			name: "server attested",
			pool: map[string]accounts.CodexOAuthCredentialOrigin{"bob@example.com": accounts.CodexOAuthOriginServerAttested},
			want: []string{"bob@example.com is now your own Codex login (~/.codex), so the pool no longer serves it."},
		},
		{
			name:  "legacy record never served",
			pool:  map[string]accounts.CodexOAuthCredentialOrigin{"bob@example.com": ""},
			never: []string{"serves it"},
		},
		{
			name:  "already your own login",
			pool:  map[string]accounts.CodexOAuthCredentialOrigin{"bob@example.com": accounts.CodexOAuthOriginInteractiveImport},
			never: []string{"serves it"},
		},
		{
			// The pre-sync copies ~/.codex's alice chain over alice's pool
			// chain before bob is exported: two records leave serving.
			name:       "the pre-sync overwrites a second pool login",
			pool:       map[string]accounts.CodexOAuthCredentialOrigin{"alice@example.com": isolated, "bob@example.com": isolated},
			codexHolds: "alice@example.com",
			want: []string{
				"bob@example.com is now your own Codex login (~/.codex), so the pool no longer serves it. To give the pool its own login for it: sr codex add bob@example.com\n",
				"alice@example.com now holds your own Codex login, copied from ~/.codex, so the pool no longer serves it. To give the pool its own login for it: sr codex add alice@example.com\n",
			},
		},
		{
			name:       "the pre-sync overwrites a record that never served",
			pool:       map[string]accounts.CodexOAuthCredentialOrigin{"alice@example.com": accounts.CodexOAuthOriginInteractiveImport, "bob@example.com": isolated},
			codexHolds: "alice@example.com",
			want:       []string{"bob@example.com is now your own Codex login (~/.codex)"},
			never:      []string{"alice@example.com now holds", "alice@example.com is now"},
		},
		{
			// Switching to the account ~/.codex already holds: the pre-sync
			// takes it out of serving, and it is said once, as the account
			// ~/.codex now holds.
			name:       "switching to the account ~/.codex holds",
			pool:       map[string]accounts.CodexOAuthCredentialOrigin{"bob@example.com": isolated},
			codexHolds: "bob@example.com",
			want:       []string{"bob@example.com is now your own Codex login (~/.codex), so the pool no longer serves it."},
			never:      []string{"now holds your own"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newCodexSwitchMachine(t)
			for email, origin := range tc.pool {
				auth := testCodexAuth(email, "acct_"+strings.SplitN(email, "@", 2)[0])
				auth.Tokens.RefreshToken = "pool-" + email
				saveCodexRecord(t, store, email, origin, auth)
			}
			if tc.codexHolds != "" {
				own := testCodexAuth(tc.codexHolds, "acct_"+strings.SplitN(tc.codexHolds, "@", 2)[0])
				own.Tokens.RefreshToken = "own-" + tc.codexHolds
				if err := accounts.WriteActiveCodexAuth(own); err != nil {
					t.Fatal(err)
				}
			}
			out, err := runCodexSwitch(store, "sr", "", "switch", "bob@example.com")
			if err != nil {
				t.Fatalf("sr switch: %v\n%s", err, out)
			}
			if !strings.Contains(out, "Switched to bob@example.com\n") {
				t.Fatalf("the switch did not switch:\n%s", out)
			}
			for _, want := range tc.want {
				if strings.Count(out, want) != 1 {
					t.Errorf("the switch does not say once %q:\n%s", want, out)
				}
			}
			for _, never := range tc.never {
				if strings.Contains(out, never) {
					t.Errorf("the switch says %q:\n%s", never, out)
				}
			}
			// The lines come before the restart advice, after the switch.
			if strings.Contains(out, "serves it") &&
				strings.Index(out, "serves it") > strings.Index(out, "Restart any running Codex") {
				t.Errorf("the cost is said after the restart advice:\n%s", out)
			}
		})
	}
}

// A trusted record that already shared ~/.codex's refresh-token chain was
// refused by the daemon before the switch, so the switch did not take it out
// of serving and says nothing about it (codexIsolationTargets is the test).
func TestCodexSwitchSaysNothingOfARecordThatDidNotServe(t *testing.T) {
	store := newCodexSwitchMachine(t)
	// The pool record's access token outlives ~/.codex's, so the pre-sync
	// keeps it, and the switch itself demotes it.
	stored := testCodexAuthExpiring("bob@example.com", "acct_bob", 2*time.Hour)
	stored.Tokens.RefreshToken = "shared-chain"
	saveCodexRecord(t, store, "bob@example.com", accounts.CodexOAuthOriginIsolatedServerLogin, stored)
	own := testCodexAuthExpiring("bob@example.com", "acct_bob", time.Hour)
	own.Tokens.RefreshToken = "shared-chain"
	if err := accounts.WriteActiveCodexAuth(own); err != nil {
		t.Fatal(err)
	}
	out, err := runCodexSwitch(store, "sr", "", "switch", "bob@example.com")
	if err != nil {
		t.Fatalf("sr switch: %v\n%s", err, out)
	}
	record, found, err := store.FindStored("bob@example.com")
	if err != nil || !found || record.OAuthCredentialOrigin != accounts.CodexOAuthOriginInteractiveImport {
		t.Fatalf("calibration: the switch did not demote the record: %+v %v %v", record.OAuthCredentialOrigin, found, err)
	}
	if strings.Contains(out, "serves it") {
		t.Fatalf("the switch says it took a record out of serving that the daemon already refused:\n%s", out)
	}
}

// pick and the picker's digit are switches too and say the same, and the
// remedy names the program typed; the label is the login email, never the
// stored key (§87).
func TestCodexPickAndPickerDigitSayWhichAccountLeftThePool(t *testing.T) {
	login := testCodexAuth("bob@example.com", "acct_bob")
	key, err := accounts.CodexOAuthIdentifier(login)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, program, in string
		args              []string
	}{
		{"pick", "sr", "", []string{"pick"}},
		{"picker digit", "sr", "1\n", nil},
		{"switch under subrouter", "subrouter", "", []string{"switch", "bob@example.com"}},
		{"switch under cx", "cx", "", []string{"switch", "bob@example.com"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newCodexSwitchMachine(t)
			saveCodexRecord(t, store, key, accounts.CodexOAuthOriginIsolatedServerLogin, login)
			out, err := runCodexSwitch(store, tc.program, tc.in, tc.args...)
			if err != nil {
				t.Fatalf("%v: %v\n%s", tc.args, err, out)
			}
			want := "bob@example.com is now your own Codex login (~/.codex), so the pool no longer serves it. " +
				"To give the pool its own login for it: " + tc.program + " codex add bob@example.com\n"
			if !strings.Contains(out, want) {
				t.Fatalf("%v does not say what it cost:\n%s\nwant:\n%s", tc.args, out, want)
			}
			if strings.Contains(out, key) {
				t.Fatalf("%v names the stored key %s:\n%s", tc.args, key, out)
			}
		})
	}
}

// `sr import` copies the person's own ~/.codex login into the pool's store,
// where the daemon refuses it. It says so for the record it made or
// overwrote: "no longer serves" when the record it overwrote served, "does not
// serve" otherwise (PATCHES §136).
func TestCodexImportSaysThePoolDoesNotServeIt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stored *accounts.CodexOAuthCredentialOrigin
		want   string
	}{
		{"new record", nil,
			"\nalice@example.com is your own Codex login (~/.codex), so the pool does not serve it. To give the pool its own login for it: sr codex add alice@example.com\n"},
		{"over a pool login", originPtr(accounts.CodexOAuthOriginIsolatedServerLogin),
			"Updated existing account: alice@example.com\n" +
				"alice@example.com is now your own Codex login (~/.codex), so the pool no longer serves it. To give the pool its own login for it: sr codex add alice@example.com\n"},
		{"over an earlier import", originPtr(accounts.CodexOAuthOriginInteractiveImport),
			"Updated existing account: alice@example.com\n" +
				"alice@example.com is your own Codex login (~/.codex), so the pool does not serve it."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newGrammarMachine(t, false)
			store := accounts.DefaultCodexStore()
			if tc.stored != nil {
				pool := testCodexAuth("alice@example.com", "acct_alice")
				pool.Tokens.RefreshToken = "pool-chain"
				saveCodexRecord(t, store, "alice@example.com", *tc.stored, pool)
			}
			own := testCodexAuth("alice@example.com", "acct_alice")
			own.Tokens.RefreshToken = "own-chain"
			if err := accounts.WriteActiveCodexAuth(own); err != nil {
				t.Fatal(err)
			}
			out, err := m.run("sr", "import")
			if err != nil {
				t.Fatalf("sr import: %v\n%s", err, out)
			}
			if !strings.Contains(out, tc.want) {
				t.Fatalf("sr import:\n%s\nwant:\n%s", out, tc.want)
			}
		})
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
	return accounts.DefaultCodexStore()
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

// runCodexSwitch runs a switch through srRunner.run (the dispatch every
// switch reaches) with in as the picker's answer, and a usage endpoint that
// says every account is fresh, so pick and the picker have a row to take.
func runCodexSwitch(store accounts.CodexStore, program, in string, args ...string) (string, error) {
	var out bytes.Buffer
	runner := srRunner{
		program: program, store: store, in: strings.NewReader(in), out: &out, errOut: &out,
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

func originPtr(origin accounts.CodexOAuthCredentialOrigin) *accounts.CodexOAuthCredentialOrigin {
	return &origin
}

// `sr switch` exports a credential to ~/.codex, OpenCode and pi as an OpenAI
// login. Another provider's API key would land there as OPENAI_API_KEY, so it
// is refused as the picker refuses its row, before anything is written
// (PATCHES §136). An OpenAI key still switches (TestSRSwitchAPIKeyWritesCodexAuthJSON).
// ~/.codex holds a pool account's own login, so a refusal placed after the
// switch's pre-sync would leave that account's record overwritten.
func TestCodexSwitchRefusesAnotherProvidersAPIKey(t *testing.T) {
	for _, program := range []string{"sr", "subrouter"} {
		t.Run(program, func(t *testing.T) {
			store := newCodexSwitchMachine(t)
			if _, _, err := store.AddProviderAPIKey(accounts.ProviderOpenRouter, "work", "sk-or-v1-test"); err != nil {
				t.Fatal(err)
			}
			pool := testCodexAuth("alice@example.com", "acct_alice")
			pool.Tokens.RefreshToken = "pool-chain"
			saveCodexRecord(t, store, "alice@example.com", accounts.CodexOAuthOriginIsolatedServerLogin, pool)
			own := testCodexAuth("alice@example.com", "acct_alice")
			own.Tokens.RefreshToken = "own-chain"
			if err := accounts.WriteActiveCodexAuth(own); err != nil {
				t.Fatal(err)
			}
			codexBefore, err := os.ReadFile(accounts.DefaultCodexAuthPath())
			if err != nil {
				t.Fatal(err)
			}
			out, err := runCodexSwitch(store, program, "", "switch", "work")
			want := "cannot switch to openrouter:work with " + program + "; openrouter credentials are selected by provider routing"
			if err == nil || err.Error() != want {
				t.Fatalf("%s switch work: %v\n%s\nwant: %s", program, err, out, want)
			}
			if after, err := os.ReadFile(accounts.DefaultCodexAuthPath()); err != nil || !bytes.Equal(after, codexBefore) {
				t.Errorf("the refused switch rewrote ~/.codex (%v)", err)
			}
			record, found, err := store.FindStored("alice@example.com")
			if err != nil || !found || record.OAuthCredentialOrigin != accounts.CodexOAuthOriginIsolatedServerLogin ||
				record.Auth.Tokens.RefreshToken != "pool-chain" {
				t.Errorf("the refused switch overwrote the pool's alice record: origin %q, found %v, %v", record.OAuthCredentialOrigin, found, err)
			}
			for _, path := range []string{opencode.DefaultAuthPath(), pi.DefaultAuthPath()} {
				if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
					t.Errorf("the refused switch wrote %s (%v)", path, statErr)
				}
			}
		})
	}
}

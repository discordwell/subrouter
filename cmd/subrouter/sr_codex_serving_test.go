package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// codexServingMachine is a machine whose Codex store holds an isolated pool
// login (alice), the person's own login that ~/.codex holds (bob,
// interactive-import), and a record from before isolated logins (carol). The
// serving daemon serves only alice (PATCHES §136).
type codexServingMachine struct {
	store accounts.CodexStore
}

func newCodexServingMachine(t *testing.T) codexServingMachine {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("SUBROUTER_STATE_DIR", filepath.Join(root, "state"))
	t.Setenv("SUBROUTER_CLOUD_CONFIG", filepath.Join(root, "cloud.json"))
	t.Setenv("SUBROUTER_SESSIONS", "")
	t.Setenv("SUBROUTER_CODEX_SERVER", "")
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "http://127.0.0.1:1")
	t.Setenv("COLUMNS", "200")
	t.Setenv("NO_COLOR", "1")
	resetRemoteGateCache()
	t.Cleanup(resetRemoteGateCache)
	m := codexServingMachine{store: accounts.CodexStore{Dir: filepath.Join(root, "state", "codex", "accounts")}}
	m.save(t, "alice@example.com", "acct_alice", accounts.CodexOAuthOriginIsolatedServerLogin)
	bob := m.save(t, "bob@example.com", "acct_bob", accounts.CodexOAuthOriginInteractiveImport)
	m.save(t, "carol@example.com", "acct_carol", "")
	if err := accounts.WriteActiveCodexAuth(bob); err != nil {
		t.Fatal(err)
	}
	return m
}

func (m codexServingMachine) save(t *testing.T, email, accountID string, origin accounts.CodexOAuthCredentialOrigin) accounts.CodexAuthFile {
	t.Helper()
	auth := testCodexAuth(email, accountID)
	if err := m.store.SaveStored(accounts.StoredCodexAccount{
		Email: email, AddedAt: time.Now().UTC().Format(time.RFC3339),
		OAuthCredentialOrigin: origin, Auth: auth,
	}); err != nil {
		t.Fatal(err)
	}
	return auth
}

func (m codexServingMachine) run(t *testing.T, program string, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	runner := srRunner{
		program: program,
		store:   m.store,
		in:      strings.NewReader(""),
		out:     &out,
		errOut:  &out,
		kimi:    fakeKimiUsageStore{},
		grok:    &fakeGrokStore{},
		client: &http.Client{Transport: srRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return usageResponse(10), nil
		})},
	}
	if err := runner.run(context.Background(), args); err != nil {
		t.Fatalf("%s %v: %v\n%s", program, args, err, out.String())
	}
	return out.String()
}

// tableLine is the table row that names account.
func tableLine(t *testing.T, text, account string) string {
	t.Helper()
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), account+" ") && !strings.Contains(line, "does not serve") {
			return line
		}
	}
	t.Fatalf("no table row for %s:\n%s", account, text)
	return ""
}

// sr status names every local Codex record the daemon refuses: its Status
// cell says "not serving", ahead of "active", and a line under the table
// names it by its label with its reason and the command that fixes it, then
// the all-at-once command for two or more. Upstream's count banner is gone.
func TestSRStatusNamesEachCodexAccountTheDaemonDoesNotServe(t *testing.T) {
	m := newCodexServingMachine(t)
	text := m.run(t, "sr", "status")

	for account, want := range map[string]string{
		"alice@example.com": "",
		"bob@example.com":   "not serving",
		"carol@example.com": "not serving",
	} {
		line := tableLine(t, text, account)
		if got := strings.Contains(line, "not serving"); got != (want != "") {
			t.Errorf("%s row says not serving = %v, want %v: %q", account, got, want != "", line)
		}
		if strings.Contains(line, "active") {
			t.Errorf("%s row says active; not serving comes first: %q", account, line)
		}
	}
	for _, want := range []string{
		"  bob@example.com does not serve the pool: it is your own Codex login (~/.codex). Give the pool its own login: sr codex add bob@example.com\n",
		"  carol@example.com does not serve the pool: it was stored before isolated logins. Give the pool its own login: sr codex add carol@example.com\n",
		"  All at once: sr codex migrate-isolation\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("sr status is missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "alice@example.com does not serve") {
		t.Errorf("sr status says the isolated login does not serve:\n%s", text)
	}
	if strings.Contains(text, "need isolated re-login") {
		t.Errorf("sr status still prints the count banner:\n%s", text)
	}
	if strings.Index(text, "does not serve") < strings.Index(text, tableLine(t, text, "carol@example.com")) {
		t.Errorf("the lines come before the table, want them under it:\n%s", text)
	}
	if strings.Contains(text, "refresh-acct") {
		t.Errorf("sr status printed a refresh token:\n%s", text)
	}
}

// One record: no all-at-once line. A personal-login record ~/.codex no
// longer holds is not called "your own Codex login": it came from it. A
// trusted record whose chain ~/.codex holds says so. The program is the one
// typed.
func TestSRStatusNotServingLinesFollowTheRecordAndTheProgram(t *testing.T) {
	m := newCodexServingMachine(t)
	if _, _, err := m.store.RemoveStored("carol@example.com"); err != nil {
		t.Fatal(err)
	}
	// ~/.codex now holds alice's own pool chain: a switch of an older build,
	// or a copied file.
	alice, _, err := m.store.FindStored("alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := accounts.WriteActiveCodexAuth(alice.Auth); err != nil {
		t.Fatal(err)
	}
	text := m.run(t, "cx", "status")
	for _, want := range []string{
		"  alice@example.com does not serve the pool: it holds the same login as your own Codex login (~/.codex). Give the pool its own login: cx codex add alice@example.com\n",
		"  bob@example.com does not serve the pool: it came from your own Codex login (~/.codex). Give the pool its own login: cx codex add bob@example.com\n",
		"  All at once: cx codex migrate-isolation\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("cx status is missing %q:\n%s", want, text)
		}
	}

	// Only bob left refused: one line, no all-at-once.
	if err := accounts.WriteActiveCodexAuth(testCodexAuth("dave@example.com", "acct_dave")); err != nil {
		t.Fatal(err)
	}
	text = m.run(t, "sr", "status")
	if !strings.Contains(text, "bob@example.com does not serve the pool") || strings.Contains(text, "All at once") ||
		strings.Contains(text, "alice@example.com does not serve") {
		t.Errorf("one refused record, want one line and no all-at-once:\n%s", text)
	}
}

// sr status --json carries the daemon's answer on each Codex account:
// serving, and why not. A refused account is not usable. The state words
// and the schema version are unchanged.
func TestSRStatusJSONSaysWhichCodexAccountsServe(t *testing.T) {
	m := newCodexServingMachine(t)
	var status srStatusJSON
	if err := json.Unmarshal([]byte(m.run(t, "sr", "status", "--json")), &status); err != nil {
		t.Fatal(err)
	}
	if status.SchemaVersion != 1 {
		t.Fatalf("schema_version = %d, want 1", status.SchemaVersion)
	}
	codex := status.Providers["codex"]
	if codex == nil || len(codex.Accounts) != 3 {
		t.Fatalf("codex accounts = %+v", codex)
	}
	want := map[string]struct {
		serving bool
		reason  string
	}{
		"alice@example.com": {true, ""},
		"bob@example.com":   {false, "personal-login"},
		"carol@example.com": {false, "legacy"},
	}
	for _, account := range codex.Accounts {
		w, ok := want[account.ID]
		if !ok {
			t.Fatalf("unexpected account %q", account.ID)
		}
		if account.Serving == nil || *account.Serving != w.serving || account.NotServingReason != w.reason {
			t.Errorf("%s: serving=%v reason=%q, want %v %q", account.ID, account.Serving, account.NotServingReason, w.serving, w.reason)
		}
		switch account.State {
		case srStatusStateError, srStatusStateCooked, srStatusStateTemp, srStatusStateActive,
			srStatusStateRec, srStatusStateProtected, srStatusStateReady, srStatusStateThrottled:
		default:
			t.Errorf("%s: state %q is a new word", account.ID, account.State)
		}
	}
	if codex.Summary.Usable != 1 || codex.Summary.Total != 3 {
		t.Errorf("summary = %+v, want 1 usable of 3", codex.Summary)
	}

	// The fields are additive: a serving account carries no reason, and the
	// raw document says so.
	raw := m.run(t, "sr", "status", "--json")
	if strings.Count(raw, `"serving": true`) != 1 || strings.Count(raw, `"serving": false`) != 2 || strings.Count(raw, `"not_serving_reason"`) != 2 {
		t.Errorf("raw JSON serving fields:\n%s", raw)
	}
}

// sr list marks a refused account after its plan.
func TestSRListMarksCodexAccountsTheDaemonDoesNotServe(t *testing.T) {
	m := newCodexServingMachine(t)
	text := m.run(t, "sr", "list")
	for account, notServing := range map[string]bool{
		"alice@example.com": false,
		"bob@example.com":   true,
		"carol@example.com": true,
	} {
		line := ""
		for _, candidate := range strings.Split(text, "\n") {
			if strings.HasPrefix(strings.TrimSpace(candidate), account) {
				line = candidate
			}
		}
		if got := strings.Contains(line, " (not serving) (added "); got != notServing {
			t.Errorf("%s: marked not serving = %v, want %v: %q", account, got, notServing, line)
		}
	}
}

// sr <email> prints the same reason and remedy for the account it shows,
// and nothing for an account that serves.
func TestSRStatusOneNamesWhyItsCodexAccountDoesNotServe(t *testing.T) {
	m := newCodexServingMachine(t)
	text := m.run(t, "sr", "carol@example.com")
	if !strings.Contains(tableLine(t, text, "carol@example.com"), "not serving") ||
		!strings.Contains(text, "  carol@example.com does not serve the pool: it was stored before isolated logins. Give the pool its own login: sr codex add carol@example.com\n") {
		t.Errorf("sr carol@example.com:\n%s", text)
	}
	if strings.Contains(text, "bob@example.com") || strings.Contains(text, "All at once") {
		t.Errorf("sr carol@example.com names another account:\n%s", text)
	}
	if text := m.run(t, "sr", "alice@example.com"); strings.Contains(text, "does not serve") || strings.Contains(text, "not serving") {
		t.Errorf("sr alice@example.com says the isolated login does not serve:\n%s", text)
	}
}

// In a shell whose login session has ended the rows are the daemon's
// (PATCHES §47), and the table names a Codex record by its stored key. The
// serving answer still comes from this machine's store, and the line names
// the record by its label, never the stored key (PATCHES §87).
func TestSRStatusFromTheDaemonStillNamesTheRecordTheDaemonRefuses(t *testing.T) {
	m := newCodexServingMachine(t)
	endedLoginSession(t, endedSupersetSession())
	previousFetch := fetchLocalDaemonUsage
	fetchLocalDaemonUsage = func(srRunner, context.Context) ([]remoteServerUsageStatus, bool, error) {
		var statuses []remoteServerUsageStatus
		for _, id := range []string{"alice@example.com", "bob@example.com", "carol@example.com"} {
			status := remoteServerUsageStatus{ID: id, Email: id, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, AuthChecked: true, AuthValid: true}
			if id != "alice@example.com" {
				status.AuthValid = false
				status.Error = (&accounts.CodexUnisolatedCredentialError{}).Error()
			}
			statuses = append(statuses, status)
		}
		return statuses, true, nil
	}
	t.Cleanup(func() { fetchLocalDaemonUsage = previousFetch })

	text := m.run(t, "sr", "status")
	if !strings.Contains(tableLine(t, text, "carol@example.com"), "not serving") {
		t.Errorf("the daemon's row for carol does not say not serving:\n%s", text)
	}
	if !strings.Contains(text, "  carol@example.com does not serve the pool: it was stored before isolated logins.") {
		t.Errorf("the line does not name carol by her label:\n%s", text)
	}
}

// The error footnote of a Codex row names a command that repairs that row
// (PATCHES §136). It said `re-add with: sr add` for every one, a bare add
// that prompts for a provider and names no account.
func TestCodexErrorFootnoteNamesTheAddThatRepairsTheRow(t *testing.T) {
	t.Setenv("COLUMNS", "200")
	unlockRemoteGateForTest(t)
	expired := errors.New("usage fetch failed: 401 Unauthorized")
	server := usageRowsFromServerUsageStatuses([]remoteServerUsageStatus{{
		ID: "codex-owner-1a2b", Email: "codex-owner-1a2b", Label: "dana@example.com",
		Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Error: expired.Error(),
	}})
	var out bytes.Buffer
	displayUsageRows(&out, "cx", append([]srUsageRow{
		{email: "erin@example.com", displayAccount: "erin@example.com", provider: accounts.ProviderCodex, authMode: accounts.AuthModeOAuth, err: expired},
		{email: "codex-owner-9f8e", provider: accounts.ProviderCodex, authMode: accounts.AuthModeOAuth, err: expired},
		{email: "apikey:work", provider: accounts.ProviderCodex, authMode: accounts.AuthModeAPIKey, err: expired},
		{email: "openrouter:team", provider: "openrouter", authMode: accounts.AuthModeAPIKey, err: expired},
	}, server...), false)
	text := out.String()
	for _, want := range []string{
		"erin@example.com [codex]: usage fetch failed: 401 Unauthorized (re-add with: cx codex add erin@example.com)",
		"codex-owner-9f8e [codex]: usage fetch failed: 401 Unauthorized (re-add with: cx codex add)",
		"work (api key) [codex]: usage fetch failed: 401 Unauthorized (re-add with: cx add-key)",
		"(re-add with: cx add-key --provider openrouter)",
		"dana@example.com [codex]: usage fetch failed: 401 Unauthorized (re-add on that server with: cx codex add dana@example.com)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("footnotes are missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "re-add with: sr add)") || strings.Contains(text, "cx add)") {
		t.Errorf("a footnote still names the bare add:\n%s", text)
	}
}

// A machine without remote.key names no server (PATCHES §17), not even in a
// footnote's repair.
func TestCodexErrorFootnoteNamesNoServerOnAKeylessMachine(t *testing.T) {
	t.Setenv("COLUMNS", "200")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	resetRemoteGateCache()
	t.Cleanup(resetRemoteGateCache)
	rows := usageRowsFromServerUsageStatuses([]remoteServerUsageStatus{{
		ID: "codex-owner-1a2b", Email: "codex-owner-1a2b", Label: "dana@example.com",
		Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Error: "usage fetch failed: 401 Unauthorized",
	}})
	var out bytes.Buffer
	displayUsageRows(&out, "sr", rows, false)
	if text := out.String(); strings.Contains(text, "server") || !strings.Contains(text, "(re-add with: sr codex add dana@example.com)") {
		t.Fatalf("keyless footnote:\n%s", text)
	}
}

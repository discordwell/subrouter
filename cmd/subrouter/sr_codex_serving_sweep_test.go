package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// A spent meter is the first thing a Status cell says, ahead of "not
// serving" (PATCHES §136): it says when the account is back, which a switch
// to it needs to know. The realistic state is an account the person uses
// themselves: a record from before isolated logins whose chain ~/.codex
// holds. Bare sr shows the meter; sr status shows the meter in the cell and
// still says under the table that the account does not serve, so nothing
// is hidden.
func TestStatusCellPutsASpentMeterAheadOfNotServing(t *testing.T) {
	for _, tc := range []struct {
		name            string
		primary, second float64
		cell            string
	}{
		{"week out", 0, 100, "week out"},
		{"5h out", 100, 55, "5h out, back "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("CODEX_HOME", "")
			t.Setenv("SUBROUTER_STATE_DIR", "")
			t.Setenv("COLUMNS", "200")
			t.Setenv("NO_COLOR", "1")
			store := accounts.DefaultCodexStore()
			auth := testCodexAuth("alice@example.com", "acct_active")
			if err := store.SaveStored(accounts.StoredCodexAccount{
				Email: "alice@example.com", AddedAt: time.Now().UTC().Format(time.RFC3339), Auth: auth,
			}); err != nil {
				t.Fatal(err)
			}
			if err := accounts.WriteActiveCodexAuth(auth); err != nil {
				t.Fatal(err)
			}
			run := func(args ...string) string {
				t.Helper()
				var out bytes.Buffer
				runner := srRunner{
					program: "sr", store: store, in: strings.NewReader(""), out: &out, errOut: &out,
					kimi: fakeKimiUsageStore{}, grok: &fakeGrokStore{},
					client: &http.Client{Transport: srRoundTripFunc(func(*http.Request) (*http.Response, error) {
						return usageResponseWindows(tc.primary, tc.second), nil
					})},
				}
				if err := runner.run(context.Background(), args); err != nil {
					t.Fatalf("sr %v: %v\n%s", args, err, out.String())
				}
				return out.String()
			}

			for _, args := range [][]string{nil, {"status"}} {
				text := run(args...)
				row := tableRowNaming(t, text, "alice@example.com")
				if !strings.Contains(row, tc.cell) || strings.Contains(row, "not serving") {
					t.Errorf("sr %v: alice's row = %q, want %q and not \"not serving\":\n%s", args, row, tc.cell, text)
				}
			}
			text := run("status")
			if want := "  alice@example.com does not serve the pool: it was stored before isolated logins. Give the pool its own login: sr codex add alice@example.com\n"; !strings.Contains(text, want) {
				t.Errorf("sr status no longer says alice does not serve, want %q:\n%s", want, text)
			}
		})
	}
}

// tableRowNaming is the table row that names account, numbered (bare sr) or
// not (sr status).
func tableRowNaming(t *testing.T, text, account string) string {
	t.Helper()
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 1 && (fields[0] == account || fields[1] == account) {
			return line
		}
	}
	t.Fatalf("no table row for %s:\n%s", account, text)
	return ""
}

// On a machine holding remote.key, a server's API-key row is repaired on
// that server, as its OAuth and Claude rows are: the footnote says so
// (PATCHES §136). It named add-key with no place, a command that adds the
// key to this machine. A machine without remote.key names no server
// (PATCHES §17).
func TestServerAPIKeyFootnoteSaysOnThatServer(t *testing.T) {
	t.Setenv("COLUMNS", "200")
	statuses := []remoteServerUsageStatus{
		{ID: "apikey:team", Email: "apikey:team", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey,
			Error: "usage fetch failed: 401 Unauthorized"},
		{ID: "kimi:team", Email: "kimi:team", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey,
			Error: "usage fetch failed: 401 Unauthorized"},
	}
	footnotes := func(t *testing.T) string {
		t.Helper()
		var out bytes.Buffer
		displayUsageRows(&out, "cx", usageRowsFromServerUsageStatuses(statuses), false)
		return out.String()
	}

	t.Run("keyed machine", func(t *testing.T) {
		unlockRemoteGateForTest(t)
		text := footnotes(t)
		for _, want := range []string{
			"team (api key) [codex]: usage fetch failed: 401 Unauthorized (re-add on that server with: cx add-key)",
			"(re-add on that server with: cx add-key --provider kimi)",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("footnotes are missing %q:\n%s", want, text)
			}
		}
	})
	t.Run("keyless machine", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
		resetRemoteGateCache()
		t.Cleanup(resetRemoteGateCache)
		text := footnotes(t)
		if strings.Contains(text, "server") || !strings.Contains(text, "(re-add with: cx add-key)") ||
			!strings.Contains(text, "(re-add with: cx add-key --provider kimi)") {
			t.Fatalf("keyless footnotes:\n%s", text)
		}
	})
}

// A not-serving line names its account exactly as the account's table row
// and sr status --json do, by the login email (PATCHES §87, §136). The line
// used DisplayName, which prefers an explicit label and gives an
// owner-keyed record with no plan claim a "[workspace ...]" suffix the row
// does not show. The stored key (codex-owner-...) never prints.
func TestNotServingLineNamesTheAccountAsItsRowDoes(t *testing.T) {
	m := newCodexServingMachine(t)
	if err := m.store.SaveStored(accounts.StoredCodexAccount{
		Email: "gina@example.com", Label: "work", AddedAt: time.Now().UTC().Format(time.RFC3339),
		Auth: testCodexAuth("gina@example.com", "acct_gina"),
	}); err != nil {
		t.Fatal(err)
	}
	frank := saveOwnerKeyedCodexRecord(t, m.store, "frank@example.com", "acct_frank_workspace", "")
	if !strings.Contains(frank.DisplayName(), "[workspace") {
		t.Fatalf("fixture: frank's DisplayName %q has no workspace suffix, so the test cannot tell the names apart", frank.DisplayName())
	}
	lines := map[string]string{
		"gina@example.com":  "  gina@example.com does not serve the pool: it was stored before isolated logins. Give the pool its own login: sr codex add gina@example.com\n",
		"frank@example.com": "  frank@example.com does not serve the pool: it was stored before isolated logins. Give the pool its own login: sr codex add frank@example.com\n",
	}

	text := m.run(t, "sr", "status")
	for account, line := range lines {
		if row := tableRowNaming(t, text, account); !strings.Contains(row, "not serving") {
			t.Errorf("%s's row does not say not serving: %q", account, row)
		}
		if !strings.Contains(text, line) {
			t.Errorf("sr status is missing %q:\n%s", line, text)
		}
	}
	if strings.Contains(text, "work does not serve") || strings.Contains(text, "[workspace") || strings.Contains(text, frank.Email) {
		t.Errorf("sr status names an account other than as its row does:\n%s", text)
	}

	var status srStatusJSON
	if err := json.Unmarshal([]byte(m.run(t, "sr", "status", "--json")), &status); err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{}
	for _, account := range status.Providers["codex"].Accounts {
		labels[account.ID] = account.Label
	}
	if labels["gina@example.com"] != "gina@example.com" || labels[frank.Email] != "frank@example.com" {
		t.Errorf("sr status --json labels = %v, want the login emails the lines print", labels)
	}

	one := m.run(t, "sr", "frank@example.com")
	if !strings.Contains(one, lines["frank@example.com"]) || strings.Contains(one, frank.Email) || strings.Contains(one, "[workspace") {
		t.Errorf("sr frank@example.com:\n%s", one)
	}

	var out bytes.Buffer
	runner := srRunner{program: "sr", store: m.store, in: strings.NewReader(""), out: &out, errOut: &out}
	if err := runner.codexAccount(context.Background(), []string{"isolation-check"}); !errors.Is(err, errCodexIsolationCheckFailed) {
		t.Fatalf("isolation-check: %v\n%s", err, out.String())
	}
	for _, line := range lines {
		if !strings.Contains(out.String(), line) {
			t.Errorf("isolation-check is missing %q:\n%s", line, out.String())
		}
	}
	if strings.Contains(out.String(), frank.Email) || strings.Contains(out.String(), "[workspace") || strings.Contains(out.String(), "work does not serve") {
		t.Errorf("isolation-check names an account other than as sr status does:\n%s", out.String())
	}
}

// Two records that share a label, one email's two workspaces, are told apart
// wherever a command lists them or asks for a sign-in, by the workspace in
// parentheses after the label; an account whose label no other record has
// prints as before (PATCHES §136). No record stores a workspace's name, so
// it is the workspace ID's first eight characters. The legacy keys
// email#workspace are the kind migrate-isolation is for. Before, both read
// "alice@example.com", and a login of the wrong one said "logged in as
// alice@example.com, expected alice@example.com".
func TestRecordsThatShareALabelAreToldApartByWorkspace(t *testing.T) {
	m := newCodexServingMachine(t)
	for _, key := range []string{"alice@example.com", "bob@example.com", "carol@example.com"} {
		if _, _, err := m.store.RemoveStored(key); err != nil {
			t.Fatal(err)
		}
	}
	if err := accounts.WriteActiveCodexAuth(testCodexAuth("dave@example.com", "acct-dave")); err != nil {
		t.Fatal(err)
	}
	first, second := "1111aaaa-0000-4000-8000-000000000001", "2222bbbb-0000-4000-8000-000000000002"
	for _, workspace := range []string{first, second} {
		if err := m.store.SaveStored(accounts.StoredCodexAccount{
			Email: "alice@example.com#" + workspace, AddedAt: time.Now().UTC().Format(time.RFC3339),
			Auth: testCodexAuth("alice@example.com", workspace),
		}); err != nil {
			t.Fatal(err)
		}
	}
	m.save(t, "erin@example.com", "acct-erin", "")
	aliceFirst, aliceSecond := "alice@example.com (workspace 1111aaaa)", "alice@example.com (workspace 2222bbbb)"

	status := m.run(t, "sr", "status")
	for _, want := range []string{
		"  " + aliceFirst + " does not serve the pool: it was stored before isolated logins. Give the pool its own login: sr codex add alice@example.com\n",
		"  " + aliceSecond + " does not serve the pool: it was stored before isolated logins. Give the pool its own login: sr codex add alice@example.com\n",
		"  erin@example.com does not serve the pool: it was stored before isolated logins.",
	} {
		if !strings.Contains(status, want) {
			t.Errorf("sr status is missing %q:\n%s", want, status)
		}
	}
	if strings.Contains(status, "erin@example.com (workspace") {
		t.Errorf("a label no other record has got a workspace:\n%s", status)
	}

	var out bytes.Buffer
	runner := srRunner{program: "sr", store: m.store, in: strings.NewReader(""), out: &out, errOut: &out}
	if err := runner.codexAccount(context.Background(), []string{"isolation-check"}); !errors.Is(err, errCodexIsolationCheckFailed) {
		t.Fatalf("isolation-check: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "  "+aliceFirst+" does not serve") || !strings.Contains(out.String(), "  "+aliceSecond+" does not serve") {
		t.Errorf("isolation-check does not tell the two apart:\n%s", out.String())
	}

	// A login of the second workspace where the first is asked for.
	out.Reset()
	fake := &recordingSRCommandRunner{loginAuth: freshLogin("alice@example.com", second)}
	runner = srRunner{program: "sr", store: m.store, in: strings.NewReader(""), out: &out, errOut: &out, cmd: fake}
	err := runner.codexAccount(context.Background(), []string{"migrate-isolation"})
	text := out.String()
	for _, want := range []string{
		"Found 3 Codex OAuth account(s) that need isolated re-login:\n" +
			"  " + aliceFirst + ": it was stored before isolated logins\n" +
			"  " + aliceSecond + ": it was stored before isolated logins\n" +
			"  erin@example.com: it was stored before isolated logins\n",
		"\nSign in as " + aliceFirst + " (1/3).\n",
		"Not migrated yet:\n  " + aliceFirst + ": it was stored before isolated logins\n  " + aliceSecond + ": it was stored before isolated logins\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("migrate-isolation output is missing %q:\n%s", want, text)
		}
	}
	if err == nil || err.Error() != "logged in as "+aliceSecond+", expected "+aliceFirst {
		t.Errorf("wrong workspace: err = %v, want both workspaces named", err)
	}
}

// enroll-isolated asks for each sign-in by a name that tells one email's
// two workspaces apart.
func TestEnrollIsolatedToldApartTwoWorkspacesOfOneEmail(t *testing.T) {
	root := t.TempDir()
	home := root + "/home"
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", home+"/.codex")
	t.Setenv("SUBROUTER_STATE_DIR", root+"/candidate")
	if err := accounts.WriteActiveCodexAuth(testCodexAuth("dave@example.com", "acct-dave")); err != nil {
		t.Fatal(err)
	}
	retiringRoot := root + "/retiring"
	retiring := rawCodexStoreForStateRoot(retiringRoot)
	first := saveOwnerKeyedCodexRecord(t, retiring, "alice@example.com", "1111aaaa-ws", "")
	second := saveOwnerKeyedCodexRecord(t, retiring, "alice@example.com", "2222bbbb-ws", "")
	ordered := inStoreOrder(first, second)
	names := map[string]string{first.Email: "alice@example.com (workspace 1111aaaa)", second.Email: "alice@example.com (workspace 2222bbbb)"}
	fake := &recordingSRCommandRunner{loginAuths: []accounts.CodexAuthFile{
		freshLogin("alice@example.com", accounts.ExtractChatGPTAccountID(ordered[0].Auth)),
		freshLogin("alice@example.com", accounts.ExtractChatGPTAccountID(ordered[1].Auth)),
	}}
	var out bytes.Buffer
	runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: &out, errOut: &out, cmd: fake}
	if err := runner.codexAccount(context.Background(), []string{"enroll-isolated", "--retiring-state-dir", retiringRoot}); err != nil {
		t.Fatalf("enroll-isolated: %v\n%s", err, out.String())
	}
	for _, want := range []string{
		"\nSign in as " + names[ordered[0].Email] + " (1/2).\n",
		"Enrolled " + names[ordered[0].Email] + " (1 remaining).\n",
		"\nSign in as " + names[ordered[1].Email] + " (2/2).\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("enroll-isolated output is missing %q:\n%s", want, out.String())
		}
	}
	assertNamesNoKeyOrToken(t, out.String(), first, second)
}

// isolation-check --json's accounts_to_migrate entries carry exactly the
// keys id, label and reason, read from the document as printed, not decoded
// into the struct that writes it, so a renamed key fails here.
func TestIsolationCheckJSONListKeysAreIDLabelReason(t *testing.T) {
	m := newCodexServingMachine(t)
	var out bytes.Buffer
	runner := srRunner{program: "sr", store: m.store, in: strings.NewReader(""), out: &out, errOut: &out}
	if err := runner.codexAccount(context.Background(), []string{"isolation-check", "--json"}); !errors.Is(err, errCodexIsolationCheckFailed) {
		t.Fatalf("isolation-check --json: %v\n%s", err, out.String())
	}
	raw := out.String()
	if !strings.Contains(raw, `{"id":"carol@example.com","label":"carol@example.com","reason":"legacy"}`) {
		t.Errorf("raw JSON has no carol entry with keys id, label, reason:\n%s", raw)
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(raw), &document); err != nil {
		t.Fatal(err)
	}
	list, ok := document["accounts_to_migrate"].([]any)
	if !ok || len(list) != 2 {
		t.Fatalf("accounts_to_migrate = %#v, want two entries", document["accounts_to_migrate"])
	}
	for _, entry := range list {
		fields, ok := entry.(map[string]any)
		if !ok || len(fields) != 3 {
			t.Fatalf("entry %#v, want exactly id, label, reason", entry)
		}
		for _, key := range []string{"id", "label", "reason"} {
			if _, ok := fields[key].(string); !ok {
				t.Errorf("entry %#v has no string %q", entry, key)
			}
		}
	}
}

// attest-legacy --dry-run sorts the records as the real run will treat them
// (PATCHES §136): a record the run attests under "would be attested", one
// it skips, here a legacy record whose chain ~/.codex holds, under "would be
// skipped" with the run's reason and remedy, and one it cannot attest
// without trying, here a record with no refresh token, under "would fail".
// The dry run listed every one under "would be attested". The real run
// then does what the dry run said.
func TestAttestLegacyDryRunListsWhatTheRunWillSkip(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", "")
	t.Setenv("SUBROUTER_STATE_DIR", "")
	store := accounts.DefaultCodexStore()
	save := func(email string, edit func(*accounts.CodexAuthFile)) accounts.CodexAuthFile {
		t.Helper()
		auth := testCodexAuth(email, "acct-"+strings.TrimSuffix(email, "@example.com"))
		if edit != nil {
			edit(&auth)
		}
		if err := store.SaveStored(accounts.StoredCodexAccount{Email: email, Auth: auth}); err != nil {
			t.Fatal(err)
		}
		return auth
	}
	save("alice@example.com", nil)
	bob := save("bob@example.com", nil)
	save("dave@example.com", func(auth *accounts.CodexAuthFile) { auth.Tokens.RefreshToken = "" })
	if err := accounts.WriteActiveCodexAuth(bob); err != nil {
		t.Fatal(err)
	}
	client := rotatingRefreshClient(t, map[string]string{"acct-alice": "alice@example.com"})
	attest := func(args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		runner := srRunner{program: "sr", store: store, in: strings.NewReader(""), out: &out, errOut: &out, client: client}
		err := runner.codexAccount(context.Background(), append([]string{"attest-legacy"}, args...))
		return out.String(), err
	}

	text, err := attest("--dry-run")
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, text)
	}
	want := "1 stored Codex OAuth account(s) would be attested:\n" +
		"  alice@example.com: it was stored before isolated logins\n" +
		"1 stored Codex OAuth account(s) would be skipped:\n" +
		"  bob@example.com: it holds the same login as your own Codex login (~/.codex). Give the pool its own login: sr codex add bob@example.com\n" +
		"1 stored Codex OAuth account(s) would fail:\n" +
		"  dave@example.com: account \"dave@example.com\" has no refresh token\n"
	if text != want {
		t.Fatalf("dry run output:\n%s\nwant:\n%s", text, want)
	}

	text, err = attest()
	if err == nil {
		t.Fatalf("the run attested a record with no refresh token:\n%s", text)
	}
	for _, line := range []string{
		"  attested alice@example.com\n",
		"  skipped  bob@example.com: it holds the same login as your own Codex login (~/.codex). Give the pool its own login: sr codex add bob@example.com\n",
		"  failed   dave@example.com: ",
		"Attested 1, skipped 1, failed 1.",
	} {
		if !strings.Contains(text, line) {
			t.Errorf("the run did not do what the dry run said, missing %q:\n%s", line, text)
		}
	}
}

// A store error that attest-legacy or migrate-isolation passes on names the
// account by its name, never its stored key (PATCHES §87, §136): the store
// quotes the key, codex-owner-<hash>, which no view prints.
func TestStoreErrorsInTheIsolationCommandsNameTheAccount(t *testing.T) {
	t.Run("attest-legacy", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("CODEX_HOME", "")
		t.Setenv("SUBROUTER_STATE_DIR", "")
		store := accounts.DefaultCodexStore()
		frank := saveOwnerKeyedCodexRecord(t, store, "frank@example.com", "acct-f", "")
		frank.Auth.Tokens.RefreshToken = ""
		if err := store.SaveStored(frank); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"--dry-run"}, nil} {
			var out bytes.Buffer
			runner := srRunner{program: "sr", store: store, in: strings.NewReader(""), out: &out, errOut: &out}
			err := runner.codexAccount(context.Background(), append([]string{"attest-legacy"}, args...))
			text := out.String()
			if err != nil {
				text += "\nerror: " + err.Error()
			}
			if !strings.Contains(text, `frank@example.com: account "frank@example.com" has no refresh token`) || strings.Contains(text, frank.Email) {
				t.Errorf("attest-legacy %v, want the store's error naming frank@example.com:\n%s", args, text)
			}
		}
	})

	t.Run("migrate-isolation", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("CODEX_HOME", "")
		t.Setenv("SUBROUTER_STATE_DIR", "")
		store := accounts.DefaultCodexStore()
		if err := accounts.WriteActiveCodexAuth(testCodexAuth("dave@example.com", "acct-d")); err != nil {
			t.Fatal(err)
		}
		frank := saveOwnerKeyedCodexRecord(t, store, "frank@example.com", "acct-f", "")
		fake := &recordingSRCommandRunner{loginAuth: freshLogin("frank@example.com", "acct-f"), onLogin: func([]string) {
			// Removed while its login is in the browser.
			if _, _, err := store.RemoveStored(frank.Email); err != nil {
				t.Error(err)
			}
		}}
		var out bytes.Buffer
		runner := srRunner{program: "sr", store: store, in: strings.NewReader(""), out: &out, errOut: &out, cmd: fake}
		err := runner.codexAccount(context.Background(), []string{"migrate-isolation"})
		if err == nil {
			t.Fatalf("migrate-isolation replaced a removed record:\n%s", out.String())
		}
		text := out.String() + "\nerror: " + err.Error()
		if err.Error() != `replace isolated credential for frank@example.com: account "frank@example.com" changed or was removed during migration` || strings.Contains(text, frank.Email) {
			t.Errorf("migrate-isolation, want the store's error naming frank@example.com:\n%s", text)
		}
	})
}

// --only that answers to two records, one by its stored key and the other
// by its login email, is refused before anything is attested or a login
// starts, and names both by a name that selects each alone (PATCHES §136).
// The legacy record's key is the very email typed, so its stored key cannot
// tell it apart; its workspace does. It used to pick the record keyed
// alice@example.com and say nothing of the other.
func TestOnlyThatNamesTwoRecordsByKeyAndEmailIsRefused(t *testing.T) {
	root := t.TempDir()
	home := root + "/home"
	stateRoot := root + "/state"
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", home+"/.codex")
	t.Setenv("SUBROUTER_STATE_DIR", root+"/candidate")
	if err := accounts.WriteActiveCodexAuth(testCodexAuth("dave@example.com", "acct-dave")); err != nil {
		t.Fatal(err)
	}
	store := rawCodexStoreForStateRoot(stateRoot)
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email: "alice@example.com", Auth: testCodexAuth("alice@example.com", "1111aaaa-legacy"),
	}); err != nil {
		t.Fatal(err)
	}
	owner := saveOwnerKeyedCodexRecord(t, store, "alice@example.com", "2222bbbb-owner", "")
	legacyName, ownerName := "alice@example.com (workspace 1111aaaa)", "alice@example.com (workspace 2222bbbb)"
	client := &http.Client{Transport: attestRoundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("an ambiguous --only refreshed a record")
		return nil, nil
	})}
	attest := func(args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: &out, errOut: &out, client: client}
		err := runner.codexAccount(context.Background(), append([]string{"attest-legacy", "--state-dir", stateRoot}, args...))
		return out.String(), err
	}

	text, err := attest("--only", "alice@example.com")
	want := `--only account "alice@example.com" names 2 Codex accounts; name one of them: "` + legacyName + `", "` + ownerName + `"`
	if err == nil || err.Error() != want {
		t.Fatalf("--only alice@example.com: err = %v, want %q\n%s", err, want, text)
	}
	for _, record := range []string{"alice@example.com", owner.Email} {
		if stored, ok, err := store.FindStoredByName(record); err != nil || !ok || stored.OAuthCredentialOrigin != "" {
			t.Fatalf("an ambiguous --only changed %s: ok=%v err=%v origin=%q", record, ok, err, stored.OAuthCredentialOrigin)
		}
	}

	// Each name the refusal gives selects its record alone; the owner key
	// still does.
	for name, wantLine := range map[string]string{
		legacyName:  "  " + legacyName + ": it was stored before isolated logins\n",
		ownerName:   "  " + ownerName + ": it was stored before isolated logins\n",
		owner.Email: "  " + ownerName + ": it was stored before isolated logins\n",
	} {
		text, err := attest("--dry-run", "--only", name)
		if err != nil || text != "1 stored Codex OAuth account(s) would be attested:\n"+wantLine {
			t.Errorf("--dry-run --only %q: err = %v\n%s", name, err, text)
		}
	}

	fake := &recordingSRCommandRunner{}
	var out bytes.Buffer
	runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: &out, errOut: &out, cmd: fake}
	err = runner.codexAccount(context.Background(), []string{"enroll-isolated", "--retiring-state-dir", stateRoot, "--only", "ALICE@example.com"})
	if err == nil || !strings.Contains(err.Error(), "names 2 Codex accounts") || fake.commandCount("codex", "login") != 0 {
		t.Fatalf("enroll-isolated --only ALICE@example.com: err = %v, logins %d\n%s", err, fake.commandCount("codex", "login"), out.String())
	}
}

// attest-legacy's and enroll-isolated's --only and the store's whole-name
// lookup (FindStoredByName, which sr remove uses) read a name by one rule,
// accounts.CodexRecordsNamed, and answer alike for every name but one kind
// (PATCHES §136): a name that is one record's stored key and another's
// login email, which the store gives to the key and --only refuses.
func TestOnlyAndTheStoreReadANameAlike(t *testing.T) {
	store := accounts.CodexStore{Dir: t.TempDir()}
	for _, record := range []accounts.StoredCodexAccount{
		{Email: "worker@example.com", Auth: testCodexAuth("worker@example.com", "ws-worker")},
		{Email: "data@example.com", Auth: testCodexAuth("data@example.com", "ws-data")},
		{Email: "codex-owner-1111", Auth: testCodexAuth("owner@example.com", "ws-owner-0001")},
		{Email: "codex-owner-aaaa", Auth: testCodexAuth("shared@example.com", "ws-shared-a")},
		{Email: "codex-owner-bbbb", Auth: testCodexAuth("shared@example.com", "ws-shared-b")},
		{Email: "alice@example.com", Auth: testCodexAuth("alice@example.com", "ws-alice-1")},
		{Email: "codex-owner-cccc", Auth: testCodexAuth("alice@example.com", "ws-alice-2")},
		{Email: "apikey:work", Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-work"}},
	} {
		if err := store.SaveStored(record); err != nil {
			t.Fatal(err)
		}
	}
	all, err := store.ListStored()
	if err != nil {
		t.Fatal(err)
	}
	answer := func(found accounts.StoredCodexAccount, ok bool, err error) string {
		switch {
		case errors.Is(err, accounts.ErrAmbiguousStoredName) || (err != nil && strings.Contains(err.Error(), "names ")):
			return "ambiguous"
		case err != nil:
			return "error: " + err.Error()
		case !ok:
			return "none"
		}
		return found.Email
	}
	for _, name := range []string{
		"worker@example.com", "WORKER@Example.com", "work", "apikey:work", "owner@example.com", "Codex-Owner-1111",
		"codex-owner-aaaa", "shared@example.com", "shared@example.com (workspace ws-share)",
		"shared@example.com (workspace ws-shared-b)", "owner@example.com (workspace ws-owner)",
		"wor", "worker", "a@example.com", "owner", "codex-owner-", "example.com", "  data@example.com  ",
	} {
		index, onlyErr := codexRecordNamed(all, strings.TrimSpace(name))
		only := answer(accounts.StoredCodexAccount{}, false, onlyErr)
		if onlyErr == nil && index >= 0 {
			only = all[index].Email
		}
		if byStore := answer(store.FindStoredByName(name)); only != byStore {
			t.Errorf("%q: --only answers %s, the store answers %s", name, only, byStore)
		}
	}
	if found, ok, err := store.FindStoredByName("alice@example.com"); err != nil || !ok || found.Email != "alice@example.com" {
		t.Errorf("the store: alice@example.com = %q ok=%v err=%v, want the record keyed by it", found.Email, ok, err)
	}
	if index, err := codexRecordNamed(all, "alice@example.com"); err == nil || index >= 0 {
		t.Errorf("--only alice@example.com = %d err=%v, want it refused", index, err)
	}
}

// Where two Codex records share a label, the `sr status` table row and the
// `sr list` line name each as its not-serving line does, with its workspace
// (PATCHES §136): a line names its account exactly as its row does. Both rows
// printed the bare email, and `sr list` printed it twice and sent the reader
// to --ids. A label no other record has prints as before.
func TestSharedLabelRowsCarryTheWorkspaceInStatusAndList(t *testing.T) {
	m := newCodexServingMachine(t)
	for _, key := range []string{"alice@example.com", "bob@example.com", "carol@example.com"} {
		if _, _, err := m.store.RemoveStored(key); err != nil {
			t.Fatal(err)
		}
	}
	if err := accounts.WriteActiveCodexAuth(testCodexAuth("dave@example.com", "acct-dave")); err != nil {
		t.Fatal(err)
	}
	first, second := "1111aaaa-0000-4000-8000-000000000001", "2222bbbb-0000-4000-8000-000000000002"
	for _, workspace := range []string{first, second} {
		if err := m.store.SaveStored(accounts.StoredCodexAccount{
			Email: "alice@example.com#" + workspace, AddedAt: time.Now().UTC().Format(time.RFC3339),
			Auth: testCodexAuth("alice@example.com", workspace),
		}); err != nil {
			t.Fatal(err)
		}
	}
	m.save(t, "erin@example.com", "acct-erin", "")
	aliceFirst, aliceSecond := "alice@example.com (workspace 1111aaaa)", "alice@example.com (workspace 2222bbbb)"

	// A table row is a line that ends with its Status cell, not a sentence.
	rowNamed := func(out, name string) bool {
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), name+" ") && !strings.Contains(line, "does not serve") {
				return true
			}
		}
		return false
	}
	status := m.run(t, "sr", "status")
	for _, name := range []string{aliceFirst, aliceSecond, "erin@example.com"} {
		if !rowNamed(status, name) {
			t.Errorf("sr status has no table row named %q:\n%s", name, status)
		}
	}
	if rowNamed(status, "alice@example.com") && !rowNamed(status, aliceFirst) {
		t.Errorf("a shared label's row is the bare email:\n%s", status)
	}
	if strings.Contains(status, "erin@example.com (workspace") {
		t.Errorf("a label no other record has got a workspace:\n%s", status)
	}
	// sr status --json labels each account as its row does.
	statusJSON := m.run(t, "sr", "status", "--json")
	for _, want := range []string{`"label": "` + aliceFirst + `"`, `"label": "` + aliceSecond + `"`, `"label": "erin@example.com"`} {
		if !strings.Contains(statusJSON, want) {
			t.Errorf("sr status --json is missing %s:\n%s", want, statusJSON)
		}
	}

	list := m.run(t, "sr", "list")
	for _, want := range []string{"  " + aliceFirst + " (not serving)", "  " + aliceSecond + " (not serving)", "  erin@example.com (not serving)"} {
		if !strings.Contains(list, want) {
			t.Errorf("sr list is missing %q:\n%s", want, list)
		}
	}
	if strings.Contains(list, "share a display name") {
		t.Errorf("sr list sent the reader to --ids for names it now tells apart:\n%s", list)
	}

	// A row's repair still pins the bare login email, not its name.
	failing, ok, err := m.store.FindStoredKey("alice@example.com#" + first)
	if err != nil || !ok {
		t.Fatalf("fixture: %v %v", ok, err)
	}
	var out bytes.Buffer
	runner := srRunner{
		program: "sr", store: m.store, in: strings.NewReader(""), out: &out, errOut: &out,
		kimi: fakeKimiUsageStore{}, grok: &fakeGrokStore{},
		client: &http.Client{Transport: srRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Header.Get("Authorization") == "Bearer "+failing.Auth.Tokens.AccessToken {
				return &http.Response{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized",
					Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"invalid_token"}}`))}, nil
			}
			return usageResponse(10), nil
		})},
	}
	if err := runner.run(context.Background(), []string{"status"}); err != nil {
		t.Fatalf("sr status: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "re-add with: sr codex add alice@example.com)") || strings.Contains(out.String(), "codex add alice@example.com (workspace") {
		t.Errorf("the failing row's repair does not pin the bare login email:\n%s", out.String())
	}
}

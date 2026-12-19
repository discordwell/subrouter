package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// The isolation commands name each Codex record the serving daemon refuses
// by its label, the login email, with its reason, never by its stored key or
// a count (PATCHES §87, §136).

// saveOwnerKeyedCodexRecord stores a Codex login under its owner key
// (codex-owner-<hash>), as every add since PATCHES §87 does, so a line that
// names the stored key instead of the label shows it. An account ID under
// eight characters keeps the label the bare email.
func saveOwnerKeyedCodexRecord(t *testing.T, store accounts.CodexStore, email, accountID string, origin accounts.CodexOAuthCredentialOrigin) accounts.StoredCodexAccount {
	t.Helper()
	auth := testCodexAuth(email, accountID)
	key, err := accounts.CodexOAuthIdentifier(auth)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key, "codex-owner-") {
		t.Fatalf("stored key = %q, want an owner key", key)
	}
	record := accounts.StoredCodexAccount{
		Email: key, AddedAt: time.Now().UTC().Format(time.RFC3339),
		OAuthCredentialOrigin: origin, Auth: auth,
	}
	if err := store.SaveStored(record); err != nil {
		t.Fatal(err)
	}
	return record
}

// assertNamesNoKeyOrToken fails when text carries a record's stored key or
// refresh token.
func assertNamesNoKeyOrToken(t *testing.T, text string, records ...accounts.StoredCodexAccount) {
	t.Helper()
	for _, record := range records {
		if strings.Contains(text, record.Email) {
			t.Errorf("output names the stored key %s:\n%s", record.Email, text)
		}
		if strings.Contains(text, record.Auth.Tokens.RefreshToken) {
			t.Errorf("output carries a refresh token:\n%s", text)
		}
	}
}

// sr doctor gives one failed row per refused record, by its label with its
// reason and the command that fixes it, and the all-at-once row for two or
// more. It used to print "N account(s) need isolated re-login".
func TestDoctorNamesEachCodexAccountTheDaemonDoesNotServe(t *testing.T) {
	isolateCloudConfig(t)
	local := healthServer(t, 200)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", local.URL+"/v1")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", "")
	t.Setenv("SUBROUTER_STATE_DIR", "")
	store := accounts.DefaultCodexStore()
	alice := saveOwnerKeyedCodexRecord(t, store, "alice@example.com", "acct-a", "")
	carol := saveOwnerKeyedCodexRecord(t, store, "carol@example.com", "acct-c", accounts.CodexOAuthOriginIsolatedServerLogin)
	doctor := func() string {
		t.Helper()
		var out bytes.Buffer
		if err := runDoctorWith(context.Background(), &fakeController{present: true}, nil, store, &out); err == nil {
			t.Fatalf("doctor passed with a refused Codex account:\n%s", out.String())
		}
		return out.String()
	}
	program := programBase()

	got := doctor()
	want := "FAIL  Codex isolation      alice@example.com does not serve the pool: it was stored before isolated logins. Give the pool its own login: " + program + " codex add alice@example.com\n"
	if !strings.Contains(got, want) {
		t.Fatalf("doctor output missing %q:\n%s", want, got)
	}
	if strings.Contains(got, "All at once") || strings.Contains(got, "carol@example.com") || strings.Contains(got, "need isolated re-login") {
		t.Fatalf("one refused account, want its row alone:\n%s", got)
	}
	assertNamesNoKeyOrToken(t, got, alice, carol)

	bob := saveOwnerKeyedCodexRecord(t, store, "bob@example.com", "acct-b", accounts.CodexOAuthOriginInteractiveImport)
	if err := accounts.WriteActiveCodexAuth(bob.Auth); err != nil {
		t.Fatal(err)
	}
	got = doctor()
	for _, want := range []string{
		"FAIL  Codex isolation      alice@example.com does not serve the pool: it was stored before isolated logins. Give the pool its own login: " + program + " codex add alice@example.com\n",
		"FAIL  Codex isolation      bob@example.com does not serve the pool: it is your own Codex login (~/.codex). Give the pool its own login: " + program + " codex add bob@example.com\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("doctor output missing %q:\n%s", want, got)
		}
	}
	allAtOnce := "FAIL  Codex isolation      All at once: " + program + " codex migrate-isolation\n"
	if index := strings.Index(got, allAtOnce); index < 0 || index < strings.LastIndex(got, "does not serve the pool") {
		t.Errorf("doctor output wants %q after the account rows:\n%s", allAtOnce, got)
	}
	assertNamesNoKeyOrToken(t, got, alice, bob, carol)
}

// sr codex isolation-check names each account it fails on, as sr status
// does, and --json lists them in accounts_to_migrate (id, label, reason),
// additive: the count, the remediation and the schema version stay, the
// deploy scripts' parse of the count still reads it, and a passing check has
// no list. The text used to say "N account(s) require migration".
func TestCodexIsolationCheckNamesEachAccountItFailsOn(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", "")
	t.Setenv("SUBROUTER_STATE_DIR", "")
	store := accounts.DefaultCodexStore()
	alice := saveOwnerKeyedCodexRecord(t, store, "alice@example.com", "acct-a", "")
	bob := saveOwnerKeyedCodexRecord(t, store, "bob@example.com", "acct-b", accounts.CodexOAuthOriginInteractiveImport)
	carol := saveOwnerKeyedCodexRecord(t, store, "carol@example.com", "acct-c", accounts.CodexOAuthOriginIsolatedServerLogin)
	if err := accounts.WriteActiveCodexAuth(bob.Auth); err != nil {
		t.Fatal(err)
	}
	check := func(args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		runner := srRunner{program: "sr", store: store, in: strings.NewReader(""), out: &out, errOut: &out}
		err := runner.codexAccount(context.Background(), append([]string{"isolation-check"}, args...))
		return out.String(), err
	}

	text, err := check()
	if !errors.Is(err, errCodexIsolationCheckFailed) {
		t.Fatalf("isolation-check error = %v, want the preflight failure", err)
	}
	want := "Codex credential isolation preflight failed:\n" +
		"  alice@example.com does not serve the pool: it was stored before isolated logins. Give the pool its own login: sr codex add alice@example.com\n" +
		"  bob@example.com does not serve the pool: it is your own Codex login (~/.codex). Give the pool its own login: sr codex add bob@example.com\n" +
		"  All at once: sr codex migrate-isolation\n"
	if alice.Email > bob.Email {
		want = "Codex credential isolation preflight failed:\n" +
			"  bob@example.com does not serve the pool: it is your own Codex login (~/.codex). Give the pool its own login: sr codex add bob@example.com\n" +
			"  alice@example.com does not serve the pool: it was stored before isolated logins. Give the pool its own login: sr codex add alice@example.com\n" +
			"  All at once: sr codex migrate-isolation\n"
	}
	if text != want {
		t.Fatalf("isolation-check text:\n%s\nwant:\n%s", text, want)
	}
	assertNamesNoKeyOrToken(t, text, alice, bob, carol)

	raw, err := check("--json")
	if !errors.Is(err, errCodexIsolationCheckFailed) {
		t.Fatalf("isolation-check --json error = %v, want the preflight failure", err)
	}
	var result codexIsolationCheckResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	if result.SchemaVersion != 1 || result.OK || result.AccountsRequiringMigration != 2 || result.Remediation != codexIsolationRemediation {
		t.Fatalf("isolation-check --json = %#v", result)
	}
	listed := map[string]codexIsolationAccount{}
	for _, account := range result.AccountsToMigrate {
		listed[account.Label] = account
	}
	wantListed := map[string]codexIsolationAccount{
		"alice@example.com": {ID: alice.Email, Label: "alice@example.com", Reason: "legacy"},
		"bob@example.com":   {ID: bob.Email, Label: "bob@example.com", Reason: "personal-login"},
	}
	if len(result.AccountsToMigrate) != 2 || !reflect.DeepEqual(listed, wantListed) {
		t.Fatalf("accounts_to_migrate = %#v, want %#v", result.AccountsToMigrate, wantListed)
	}
	// deploy-laptop.sh and deploy-box.sh read the count with sed.
	if !strings.Contains(raw, `"accounts_requiring_migration":2,`) {
		t.Fatalf("the count the deploy scripts parse moved:\n%s", raw)
	}

	for _, record := range []accounts.StoredCodexAccount{alice, bob} {
		if _, _, err := store.RemoveStored(record.Email); err != nil {
			t.Fatal(err)
		}
	}
	raw, err = check("--json")
	if err != nil || strings.Contains(raw, "accounts_to_migrate") {
		t.Fatalf("a passing check, want no list: err=%v\n%s", err, raw)
	}
}

// inStoreOrder is records in the order a store lists them: by stored key.
func inStoreOrder(records ...accounts.StoredCodexAccount) []accounts.StoredCodexAccount {
	ordered := append([]accounts.StoredCodexAccount(nil), records...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Email < ordered[j].Email })
	return ordered
}

// freshLogin is an isolated login of email's account with a chain of its own.
func freshLogin(email, accountID string) accounts.CodexAuthFile {
	auth := testCodexAuth(email, accountID)
	auth.Tokens.RefreshToken = "isolated-" + accountID
	return auth
}

// sr codex migrate-isolation lists the accounts it will sign in, each by its
// label with its reason, then asks for each login by label. It used to say
// "Sign in as codex-owner-<hash>", a name no login page shows.
func TestCodexMigrateIsolationNamesEachAccountItSignsIn(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", "")
	t.Setenv("SUBROUTER_STATE_DIR", "")
	store := accounts.DefaultCodexStore()
	if err := accounts.WriteActiveCodexAuth(testCodexAuth("dave@example.com", "acct-d")); err != nil {
		t.Fatal(err)
	}
	alice := saveOwnerKeyedCodexRecord(t, store, "alice@example.com", "acct-a", "")
	bob := saveOwnerKeyedCodexRecord(t, store, "bob@example.com", "acct-b", accounts.CodexOAuthOriginInteractiveImport)
	ordered := inStoreOrder(alice, bob)
	reasons := map[string]string{
		alice.Email: "alice@example.com: it was stored before isolated logins",
		bob.Email:   "bob@example.com: it came from your own Codex login (~/.codex)",
	}
	logins := map[string]accounts.CodexAuthFile{
		alice.Email: freshLogin("alice@example.com", "acct-a"),
		bob.Email:   freshLogin("bob@example.com", "acct-b"),
	}
	fake := &recordingSRCommandRunner{loginAuths: []accounts.CodexAuthFile{logins[ordered[0].Email], logins[ordered[1].Email]}}
	var out bytes.Buffer
	runner := srRunner{program: "sr", store: store, in: strings.NewReader(""), out: &out, errOut: &out, cmd: fake}
	if err := runner.codexAccount(context.Background(), []string{"migrate-isolation"}); err != nil {
		t.Fatalf("migrate-isolation: %v\n%s", err, out.String())
	}
	text := out.String()
	for _, want := range []string{
		"Found 2 Codex OAuth account(s) that need isolated re-login:\n  " + reasons[ordered[0].Email] + "\n  " + reasons[ordered[1].Email] + "\n",
		"\nSign in as " + ordered[0].LoginEmail() + " (1/2).\n",
		"\nSign in as " + ordered[1].LoginEmail() + " (2/2).\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("migrate-isolation output missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Sign in as codex-owner-") || strings.Contains(text, "  codex-owner-") {
		t.Errorf("migrate-isolation names a stored key where it asks for a login:\n%s", text)
	}
	if targets, err := codexIsolationTargets(store); err != nil || len(targets) != 0 {
		t.Fatalf("targets after = %d, err=%v", len(targets), err)
	}
}

// When a migration stops, it names what is left, by label with reason, and
// a wrong login names the account it expected by its label. It used to say
// "1 account(s) still need migration" and "expected codex-owner-<hash>".
func TestCodexMigrateIsolationNamesWhatIsLeftWhenItStops(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", "")
	t.Setenv("SUBROUTER_STATE_DIR", "")
	store := accounts.DefaultCodexStore()
	if err := accounts.WriteActiveCodexAuth(testCodexAuth("dave@example.com", "acct-d")); err != nil {
		t.Fatal(err)
	}
	alice := saveOwnerKeyedCodexRecord(t, store, "alice@example.com", "acct-a", "")
	fake := &recordingSRCommandRunner{loginAuth: freshLogin("wrong@example.com", "acct-w")}
	var out bytes.Buffer
	runner := srRunner{program: "sr", store: store, in: strings.NewReader(""), out: &out, errOut: &out, cmd: fake}
	err := runner.codexAccount(context.Background(), []string{"migrate-isolation"})
	if err == nil || err.Error() != "logged in as wrong@example.com, expected alice@example.com" {
		t.Fatalf("error = %v, want the expected account by its label", err)
	}
	if want := "No stored credential was changed for this login.\nNot migrated yet:\n  alice@example.com: it was stored before isolated logins\n"; !strings.Contains(out.String(), want) {
		t.Fatalf("migrate-isolation output missing %q:\n%s", want, out.String())
	}
	assertNamesNoKeyOrToken(t, out.String(), alice)
}

// sr codex enroll-isolated asks for each login by label and names each
// account it enrolls by label.
func TestCodexEnrollIsolatedNamesEachAccountItSignsIn(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	candidateRoot := filepath.Join(root, "candidate")
	retiringRoot := filepath.Join(root, "retiring")
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("SUBROUTER_STATE_DIR", candidateRoot)
	if err := accounts.WriteActiveCodexAuth(testCodexAuth("dave@example.com", "acct-d")); err != nil {
		t.Fatal(err)
	}
	alice := saveOwnerKeyedCodexRecord(t, rawCodexStoreForStateRoot(retiringRoot), "alice@example.com", "acct-a", "")
	fake := &recordingSRCommandRunner{loginAuth: freshLogin("alice@example.com", "acct-a")}
	var out bytes.Buffer
	runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: &out, errOut: &out, cmd: fake}
	if err := runner.codexAccount(context.Background(), []string{"enroll-isolated", "--retiring-state-dir", retiringRoot}); err != nil {
		t.Fatalf("enroll-isolated: %v\n%s", err, out.String())
	}
	for _, want := range []string{"\nSign in as alice@example.com (1/1).\n", "Enrolled alice@example.com (0 remaining).\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("enroll-isolated output missing %q:\n%s", want, out.String())
		}
	}
	assertNamesNoKeyOrToken(t, out.String(), alice)
}

// rotatingRefreshClient answers a refresh of a testCodexAuth chain
// ("refresh-<accountID>") with the same owner's tokens on a new chain.
func rotatingRefreshClient(t *testing.T, owners map[string]string) *http.Client {
	t.Helper()
	return &http.Client{Transport: attestRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		var payload struct {
			RefreshToken string `json:"refresh_token"`
		}
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		accountID := strings.TrimPrefix(payload.RefreshToken, "refresh-")
		email, ok := owners[accountID]
		if !ok {
			t.Fatalf("refresh of an unknown chain %q", payload.RefreshToken)
		}
		next := testCodexAuth(email, accountID)
		body, _ := json.Marshal(map[string]string{
			"access_token":  next.Tokens.AccessToken,
			"refresh_token": "rotated-" + accountID,
			"id_token":      next.Tokens.IDToken,
		})
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}, nil
	})}
}

// --only on attest-legacy takes the label sr status prints, the login email,
// in any case, as well as the stored key, and only a whole name: a fragment
// selects nothing, a name two records share is refused with a name that
// selects each, and two names of one record are a duplicate. It used to take only
// the stored key, codex-owner-<hash>, which no view prints. The dry run and
// each result name the account by its label with its reason.
func TestCodexAttestLegacyOnlyTakesTheLabel(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	stateRoot := filepath.Join(root, "state")
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	store := rawCodexStoreForStateRoot(stateRoot)
	alice := saveOwnerKeyedCodexRecord(t, store, "alice@example.com", "acct-a", "")
	bob := saveOwnerKeyedCodexRecord(t, store, "bob@example.com", "acct-b", "")
	client := rotatingRefreshClient(t, map[string]string{"acct-a": "alice@example.com", "acct-b": "bob@example.com", "acct-x": "alice@example.com"})
	attest := func(args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: &out, errOut: &out, client: client}
		err := runner.codexAccount(context.Background(), append([]string{"attest-legacy", "--state-dir", stateRoot}, args...))
		return out.String(), err
	}
	origin := func(record accounts.StoredCodexAccount) accounts.CodexOAuthCredentialOrigin {
		t.Helper()
		stored, ok, err := store.FindStored(record.Email)
		if err != nil || !ok {
			t.Fatalf("find %s: ok=%v err=%v", record.Email, ok, err)
		}
		return stored.OAuthCredentialOrigin
	}

	text, err := attest("--dry-run", "--only", "ALICE@example.com")
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, text)
	}
	if want := "1 stored Codex OAuth account(s) would be attested:\n  alice@example.com: it was stored before isolated logins\n"; text != want {
		t.Fatalf("dry run output:\n%s\nwant:\n%s", text, want)
	}

	for _, fragment := range []string{"alice", "example.com", "alice@example"} {
		if text, err := attest("--only", fragment); err == nil || !strings.Contains(err.Error(), "is not a stored Codex OAuth identity that needs attestation") {
			t.Fatalf("--only %s: err = %v, want no account selected\n%s", fragment, err, text)
		}
	}
	if _, err := attest("--only", "alice@example.com", "--only", alice.Email); err == nil || !strings.Contains(err.Error(), "duplicate --only account selector") {
		t.Fatalf("two names of one record: err = %v, want a duplicate", err)
	}
	if origin(alice) != "" || origin(bob) != "" {
		t.Fatal("a refused --only attested a record")
	}

	text, err = attest("--only", "alice@example.com")
	if err != nil {
		t.Fatalf("attest alice: %v\n%s", err, text)
	}
	if !strings.Contains(text, "  attested alice@example.com\n") || strings.Contains(text, "bob@example.com") {
		t.Fatalf("attest --only alice@example.com output:\n%s", text)
	}
	if origin(alice) != accounts.CodexOAuthOriginServerAttested || origin(bob) != "" {
		t.Fatalf("after --only alice@example.com: alice=%q bob=%q", origin(alice), origin(bob))
	}
	assertNamesNoKeyOrToken(t, text, alice, bob)

	// The stored key still selects.
	if text, err := attest("--only", bob.Email); err != nil || origin(bob) != accounts.CodexOAuthOriginServerAttested {
		t.Fatalf("attest --only <stored key>: err=%v origin=%q\n%s", err, origin(bob), text)
	}

	// Two workspaces of one email share the label; their workspaces tell them
	// apart, and the refusal names each by a name that selects it alone
	// (PATCHES §136), not by its stored key (§87).
	first := saveOwnerKeyedCodexRecord(t, store, "carol@example.com", "acct-c", "")
	second := saveOwnerKeyedCodexRecord(t, store, "carol@example.com", "acct-x", "")
	_, err = attest("--only", "carol@example.com")
	if err == nil || !strings.Contains(err.Error(), `--only account "carol@example.com" names 2 Codex accounts; name one of them: `) ||
		!strings.Contains(err.Error(), `"carol@example.com (workspace acct-c)"`) || !strings.Contains(err.Error(), `"carol@example.com (workspace acct-x)"`) ||
		strings.Contains(err.Error(), first.Email) || strings.Contains(err.Error(), second.Email) {
		t.Fatalf("a shared label: err = %v, want both named by their workspaces", err)
	}
	if origin(first) != "" || origin(second) != "" {
		t.Fatal("an ambiguous --only attested a record")
	}
}

// --only on enroll-isolated takes the label as attest-legacy does, before any
// login.
func TestCodexEnrollIsolatedOnlyTakesTheLabel(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	candidateRoot := filepath.Join(root, "candidate")
	retiringRoot := filepath.Join(root, "retiring")
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("SUBROUTER_STATE_DIR", candidateRoot)
	retiring := rawCodexStoreForStateRoot(retiringRoot)
	saveOwnerKeyedCodexRecord(t, retiring, "alice@example.com", "acct-a", "")
	bob := saveOwnerKeyedCodexRecord(t, retiring, "bob@example.com", "acct-b", "")
	enroll := func(only string, fake *recordingSRCommandRunner) (string, error) {
		t.Helper()
		var out bytes.Buffer
		runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: &out, errOut: &out, cmd: fake}
		err := runner.codexAccount(context.Background(), []string{"enroll-isolated", "--retiring-state-dir", retiringRoot, "--only", only})
		return out.String(), err
	}

	refused := &recordingSRCommandRunner{}
	if _, err := enroll("bob", refused); err == nil || !strings.Contains(err.Error(), `--only account "bob" is not a retiring Codex OAuth identity`) {
		t.Fatalf("--only bob: err = %v, want no account selected", err)
	}
	if refused.commandCount("codex", "login") != 0 {
		t.Fatal("a refused --only started a login")
	}

	fake := &recordingSRCommandRunner{loginAuth: freshLogin("bob@example.com", "acct-b")}
	text, err := enroll("Bob@Example.com", fake)
	if err != nil {
		t.Fatalf("enroll --only Bob@Example.com: %v\n%s", err, text)
	}
	stored, err := rawCodexStoreForStateRoot(candidateRoot).ListStoredReadOnly()
	if err != nil || len(stored) != 1 || stored[0].Email != bob.Email {
		t.Fatalf("candidate accounts = %d, err=%v; want bob alone", len(stored), err)
	}
	if !strings.Contains(text, "Enrolled bob@example.com (0 remaining).") {
		t.Fatalf("enroll output:\n%s", text)
	}
}

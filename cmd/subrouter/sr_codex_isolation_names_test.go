package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

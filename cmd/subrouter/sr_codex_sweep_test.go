package main

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
)

// The pin of a Codex add is the address itself (PATCHES §136). A display form
// such as `Alice <a@example.com>` passed the shape check, the browser login
// ran, and only then was the login refused as "expected Alice
// <a@example.com>". It is refused before any login, naming the address.
func TestCodexAddPinIsABareAddress(t *testing.T) {
	for _, args := range [][]string{
		{"codex", "add", "<a@example.com>"},
		{"codex", "add", "Alice <a@example.com>"},
		{"add", "codex", "--email", "<a@example.com>"},
		{"codex", "add", "--email=Alice <a@example.com>"},
	} {
		m := newGrammarMachine(t)
		_, err := m.run("sr", args...)
		typed := args[len(args)-1]
		typed = strings.TrimPrefix(typed, "--email=")
		want := "usage: sr codex add [<email>] [--device-auth]: \"" + typed + "\" is not a bare email; give the address alone: a@example.com"
		if err == nil || err.Error() != want {
			t.Errorf("sr %q: %v\nwant %s", args, err, want)
		}
		if runs := m.codexInvocations(); len(runs) > 0 {
			t.Errorf("sr %q started a login: %v", args, runs)
		}
	}

	// A server add parses with the same function.
	runner, fake, box := newCodexBoxMachine(t, "a@example.com")
	err := runner.run(context.Background(), []string{"codex", "add", "Alice <a@example.com>"})
	if err == nil || !strings.Contains(err.Error(), "is not a bare email") {
		t.Errorf("server add of a display form: %v", err)
	}
	if fake.hasCommand("codex", "login") || box.imported() {
		t.Error("the server add started a login or uploaded")
	}
}

// `sr add <email>` names no provider. With a server selected it answers as it
// does on this machine's pool, naming the Codex add that takes the email, and
// a word that is no provider gets the usage error it got before PATCHES §136,
// not a Codex message about emails. It ran a pinned Codex login to the server
// and told `sr add qwen` that "qwen" is not an email.
func TestAddWithoutAProviderWordAnswersAlikeEverywhere(t *testing.T) {
	const want = "unknown provider \"fresh@example.com\"; a Codex account is added with 'sr codex add fresh@example.com'"
	m := newGrammarMachine(t)
	// An option before the email does not change the answer: the pool read
	// the option as the provider word and named the bare `sr add codex`.
	for _, args := range [][]string{{"add", "fresh@example.com"}, {"add", "--device-auth", "fresh@example.com"}} {
		if _, err := m.run("sr", args...); err == nil || err.Error() != want {
			t.Errorf("sr %s on this machine's pool: %v\nwant %s", strings.Join(args, " "), err, want)
		}
	}
	if runs := m.codexInvocations(); len(runs) > 0 {
		t.Errorf("sr add <email> started a login: %v", runs)
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"add", "fresh@example.com"}, want},
		{[]string{"add", "fresh@example.com", "--device-auth"}, want},
		{[]string{"add", "--device-auth", "fresh@example.com"}, want},
		{[]string{"add", "qwen"}, "usage: sr codex add [<email>] [--device-auth]: unexpected arguments: qwen"},
		{[]string{"add", "anthropic-key"}, "usage: sr codex add [<email>] [--device-auth]: unexpected arguments: anthropic-key"},
	} {
		runner, fake, box := newCodexBoxMachine(t, "fresh@example.com")
		err := runner.run(context.Background(), tc.args)
		if err == nil || err.Error() != tc.want {
			t.Errorf("sr %s with a server selected: %v\nwant %s", strings.Join(tc.args, " "), err, tc.want)
		}
		if fake.hasCommand("codex", "login") || box.imported() {
			t.Errorf("sr %s with a server selected started a login or uploaded", strings.Join(tc.args, " "))
		}
	}

	// The Codex add itself still reaches the server, with or without a pin.
	for _, args := range [][]string{{"add", "--device-auth"}, {"add", "codex", "fresh@example.com"}} {
		runner, _, box := newCodexBoxMachine(t, "fresh@example.com")
		if err := runner.run(context.Background(), args); err != nil || !box.imported() {
			t.Errorf("sr %s with a server selected: %v, uploaded %v", strings.Join(args, " "), err, box.imported())
		}
	}
}

// `sr add --email <email>` with no provider word, on this machine's pool,
// answers as `sr add <email>` does (PATCHES §136). It answered `unknown
// provider "--email"` and named no Codex add.
func TestAddWithOnlyAnEmailOptionNamesTheCodexAdd(t *testing.T) {
	const want = "unknown provider \"fresh@example.com\"; a Codex account is added with 'sr codex add fresh@example.com'"
	m := newGrammarMachine(t)
	for _, args := range [][]string{
		{"add", "--email", "fresh@example.com"},
		{"add", "--email=fresh@example.com"},
		{"add", "--device-auth", "--email", "fresh@example.com"},
	} {
		if _, err := m.run("sr", args...); err == nil || err.Error() != want {
			t.Errorf("sr %s on this machine's pool: %v\nwant %s", strings.Join(args, " "), err, want)
		}
	}
	if runs := m.codexInvocations(); len(runs) > 0 {
		t.Errorf("sr add --email <email> started a login: %v", runs)
	}
}

// An add prints only a plan tier it read (PATCHES §136). Its plan is the
// login token's chatgpt_plan_type claim, and the one recorded reading of that
// claim on a Pro account is "pro" on an account billed $200 (§113.2), so
// "pro" cannot tell Pro 100 from Pro 200 from Pro 500: the add says "Pro".
// It said "Pro 200", the status table's label for the usage answer's "pro". A
// claim that reads "unknown" is left out, as an absent one is.
func TestCodexAddPrintsOnlyThePlanTierItRead(t *testing.T) {
	for _, tc := range []struct{ claim, want string }{
		{"pro", "Added Codex account fresh@example.com (Pro) to this machine's pool.\n"},
		{"PRO", "Added Codex account fresh@example.com (Pro) to this machine's pool.\n"},
		{"prolite", "Added Codex account fresh@example.com (Pro 100) to this machine's pool.\n"},
		{"promax", "Added Codex account fresh@example.com (Pro 500) to this machine's pool.\n"},
		{"plus", "Added Codex account fresh@example.com (Plus ($20)) to this machine's pool.\n"},
		{"unknown", "Added Codex account fresh@example.com to this machine's pool.\n"},
		{"Unknown", "Added Codex account fresh@example.com to this machine's pool.\n"},
	} {
		m := newGrammarMachine(t)
		m.cannedCodexLogin(testCodexAuthOnPlan("fresh@example.com", "acct_fresh", tc.claim))
		out, err := m.run("sr", "codex", "add", "fresh@example.com")
		if err != nil {
			t.Fatalf("sr codex add on %q: %v\n%s", tc.claim, err, out)
		}
		if !strings.Contains(out, "\n"+tc.want) {
			t.Errorf("an add whose claim reads %q:\n%s\nwant the line %q", tc.claim, out, tc.want)
		}
	}
}

// When a switch's pre-sync has copied ~/.codex's login over a pool record
// that served, the line about that record is printed even when the switch is
// then refused or fails (PATCHES §136): the record is out of serving either
// way. It was printed only after a switch that went through, so `sr switch`
// to a cooked account took a serving account out of the pool silently.
func TestCodexSwitchThatStopsAfterItsPreSyncStillSaysWhatItCost(t *testing.T) {
	isolated := accounts.CodexOAuthOriginIsolatedServerLogin
	for _, tc := range []struct {
		name, codexHolds, want string
	}{
		{"the pre-sync overwrote another pool login", "alice@example.com",
			"alice@example.com now holds your own Codex login, copied from ~/.codex, so the pool no longer serves it. To give the pool its own login for it: sr codex add alice@example.com\n"},
		{"the pre-sync overwrote the target", "bob@example.com",
			"bob@example.com now holds your own Codex login, copied from ~/.codex, so the pool no longer serves it. To give the pool its own login for it: sr codex add bob@example.com\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newCodexSwitchMachine(t)
			for _, email := range []string{"alice@example.com", "bob@example.com"} {
				auth := testCodexAuth(email, "acct_"+strings.SplitN(email, "@", 2)[0])
				auth.Tokens.RefreshToken = "pool-" + email
				saveCodexRecord(t, store, email, isolated, auth)
			}
			own := testCodexAuth(tc.codexHolds, "acct_"+strings.SplitN(tc.codexHolds, "@", 2)[0])
			own.Tokens.RefreshToken = "own-" + tc.codexHolds
			if err := accounts.WriteActiveCodexAuth(own); err != nil {
				t.Fatal(err)
			}
			// bob's week is spent, so the switch is refused after the pre-sync.
			serveLocalDaemonUsage(t, []proxy.AccountUsageStatus{{AccountStatus: proxy.AccountStatus{ID: "bob@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth},
				Windows: codexWindows(100)}}, true, nil)
			var out bytes.Buffer
			runner := srRunner{program: "sr", store: store, in: strings.NewReader(""), out: &out, errOut: &out, client: &http.Client{}}
			err := runner.run(context.Background(), []string{"switch", "bob@example.com"})
			if err == nil || !strings.Contains(err.Error(), "cannot switch to bob@example.com: account is cooked") {
				t.Fatalf("calibration: the switch was not refused as cooked: %v\n%s", err, out.String())
			}
			record, found, findErr := store.FindStored(tc.codexHolds)
			if findErr != nil || !found || record.OAuthCredentialOrigin != accounts.CodexOAuthOriginInteractiveImport {
				t.Fatalf("calibration: the pre-sync did not take %s out of serving: %+v %v %v", tc.codexHolds, record.OAuthCredentialOrigin, found, findErr)
			}
			if strings.Count(out.String(), tc.want) != 1 {
				t.Fatalf("the refused switch does not say once what it cost:\n%s\nwant:\n%s", out.String(), tc.want)
			}
			if strings.Contains(out.String(), "is now your own Codex login") {
				t.Fatalf("the refused switch says ~/.codex took the target:\n%s", out.String())
			}
		})
	}
}

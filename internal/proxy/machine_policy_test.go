package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/tenant"
	"github.com/discordwell/subrouter/selectacct"
)

// The rule on sharing (--sharing-policy) serves a host of several teams, whose laptops borrow logins and call the provider
// themselves. Nobody here runs one, so these tests are what holds it.

// borrows is the account that a machine is lent for its chat, or the status of a refusal.
func borrows(t *testing.T, lender http.Handler, path, machine string) string {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(fmt.Sprintf(`{"provider":"codex","sessionId":"chat of %s"}`, machine)))
	r.RemoteAddr = "127.0.0.1:4000" // the web server in front, which says who asks behind what the borrower says
	r.Header.Set("X-Forwarded-For", "198.51.100.1, "+machine)
	w := httptest.NewRecorder()
	lender.ServeHTTP(w, r)
	var answer struct{ Lease struct{ AccountID string } }
	if w.Code != http.StatusOK {
		return fmt.Sprint(w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	return answer.Lease.AccountID
}

// lendsUnder is a server that lends these logins, the first the best, under a rule.
func lendsUnder(t *testing.T, rule *MachinePolicy, log *slog.Logger, ids ...string) http.Handler {
	t.Helper()
	var logins []accounts.Account
	var scores []selectacct.Score
	for i, id := range ids {
		logins = append(logins, login(id, accounts.ProviderCodex))
		scores = append(scores, selectacct.Score{AccountID: id, Headroom: 1 - float64(i)/2, ShortHeadroom: 1})
	}
	server := lends(t, logins...)
	server.SchedulerRef.Set(selectacct.NewScheduler(scores))
	server.MachinePolicy, server.Logger = rule, log
	var loans loanBook
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loans.handleIssue(server, tenant.Tenant{ID: "team"}, w, r)
	})
}

// Until 2026-12-29 the rule never heard of a login that was lent, which is the one case that it is for.
func TestAnEnforcedRuleOnSharingHoldsForLoans(t *testing.T) {
	dir := t.TempDir()
	open := func() http.Handler {
		return lendsUnder(t, NewMachinePolicy(dir, MachinePolicyEnforce, true), nil, "a")
	}
	server := open()
	synctest.Test(t, func(t *testing.T) {
		is := func(what, machine, want string) {
			t.Helper()
			if got := borrows(t, server, "/_subrouter/leases", machine); got != want {
				t.Errorf("%s: %s, want %s", what, got, want)
			}
		}
		machine := func(n int) string { return fmt.Sprintf("203.0.113.%d", n) }
		for n := range selectacct.MaxMachinesPerAccount {
			is(fmt.Sprint("machine ", n), machine(n), "a")
			is("another one meanwhile", machine(n+1), "503")
			time.Sleep(leaseIdleTTL + time.Second)
		}
		late := machine(selectacct.MaxMachinesPerAccount)
		is("one more than may use an account in a month", late, "503")
		server = open()
		is("the same after a restart", late, "503")
		is("one that has its place, after a restart", machine(0), "a")
		time.Sleep(bindingWindow + time.Second)
		is("once the month is over", late, "a")
	})
	server = lendsUnder(t, NewMachinePolicy(t.TempDir(), MachinePolicyEnforce, true), nil, "a", "b")
	synctest.Test(t, func(t *testing.T) {
		for i, want := range []string{"a", "a", "b"} { // the second machine takes the account of a chat that is silent
			if got := borrows(t, server, "/", fmt.Sprintf("203.0.113.%d", i%2)); got != want {
				t.Errorf("loan %d is of %s, want %s", i, got, want)
			}
			if i == 0 {
				time.Sleep(leaseIdleTTL + time.Second)
			}
		}
	})
}

// Two teams may each have an account of one name. Until 2026-12-29 the laptop of one team kept the other from its own.
func TestTheRuleOnSharingIsEachTeamsOwn(t *testing.T) {
	root := t.TempDir()
	base := Server{
		Sessions: newSessionStore(t), Scheduler: selectacct.NewScheduler(nil), MaxBodyBytes: 1024, MachinePolicy: NewMachinePolicy(root, MachinePolicyEnforce, true),
		ScoreAccounts: func(context.Context, []accounts.Account) ([]selectacct.Score, int) { return nil, 0 },
	}
	registry := tenant.NewRegistry(root)
	lender := (&MultiTenant{Base: base, Registry: registry, Enabled: true}).Handler(base.Handler())
	for i, name := range []string{"one", "two"} {
		team, key, err := registry.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		store := accounts.CodexStore{Dir: filepath.Join(registry.Dir(team.ID), "codex", "accounts")}
		if err := store.SaveStored(proxyStoredOAuthAccount("work@example.com", "work", time.Now().Add(240*time.Hour))); err != nil {
			t.Fatal(err)
		}
		path := "/t/" + key + "/_subrouter/leases"
		if got := borrows(t, lender, path, fmt.Sprintf("203.0.113.%d", i)); !strings.Contains(got, "work") {
			t.Errorf("the first laptop of team %s: %s", name, got)
		}
		if got := borrows(t, lender, path, "203.0.113.9"); got != "503" {
			t.Errorf("the second laptop of team %s, whose account is in use: %s", name, got)
		}
	}
}

// Off, the rule sends no loan elsewhere, refuses none and writes nothing. It is off by itself where no login is lent, since the
// provider then sees one machine, this one. While it watches, as it does until somebody says otherwise, it only writes and logs.
func TestARuleOnSharingThatIsNotEnforcedChangesNoLoan(t *testing.T) {
	const before, now = "203.0.113.1", "203.0.113.2"
	for _, tc := range []struct {
		mode   MachinePolicyMode
		lends  bool
		writes bool
		want   string // the best account, or the one that this machine had before
	}{
		{MachinePolicyOff, true, false, "best"}, {MachinePolicyEnforce, false, false, "best"},
		{MachinePolicyObserve, true, true, "best"}, {MachinePolicyEnforce, true, true, "had"},
	} {
		dir, said := t.TempDir(), &bytes.Buffer{}
		rule := NewMachinePolicy(dir, tc.mode, tc.lends)
		rule.Note(account.ProviderCodex, "had", now)
		rule.Note(account.ProviderCodex, "best", before) // and holds it
		got := borrows(t, lendsUnder(t, rule, slog.New(slog.NewTextHandler(said, nil)), "best", "had"), "/", now)
		_, err := os.Stat(filepath.Join(dir, "machine-bindings.json"))
		watched := strings.Contains(said.String(), "machine sharing decision")
		if got != tc.want || (err == nil) != tc.writes || watched != (tc.mode == MachinePolicyObserve) {
			t.Errorf("%s, lends %v: lent %s, want %s; a record %v; said:\n%s", tc.mode, tc.lends, got, tc.want, err == nil, said)
		}
	}
}

// A fault in the record must not refuse a turn, nor stop the server.
func TestABrokenRecordOfMachinesRefusesNobody(t *testing.T) {
	for _, body := range []string{"{ this is not json", "null", "[]", ""} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "machine-bindings.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := borrows(t, lendsUnder(t, NewMachinePolicy(dir, MachinePolicyEnforce, true), nil, "a"), "/", "203.0.113.1"); got != "a" {
			t.Errorf("over %q a loan ends with %s", body, got)
		}
	}
}

// Telemetry and the like is no turn: it gives its chat no account, and takes no machine's place at one.
func TestARequestBesideTheChatsTakesNoPlace(t *testing.T) {
	for path, places := range map[string]int{codexAnalyticsPath: 0, "/v1/responses": 1} {
		const chat = "019a4d2e-0000-7000-8000-000000000009"
		server, store, provider, _ := coldCodexSideFixture(t, nil)
		server.MachinePolicy = NewMachinePolicy(t.TempDir(), MachinePolicyObserve, true)
		r := requestFromHere(http.MethodPost, path, strings.NewReader(`{}`))
		r.Header = http.Header{"Content-Type": {"application/json"}, "X-Subrouter-Agent": {"codex"}, "X-Codex-Window-Id": {chat + ":0"}}
		server.Handler().ServeHTTP(httptest.NewRecorder(), r)
		taken := 0
		for _, id := range []string{"hot", "cool"} {
			taken += len(server.MachinePolicy.Bindings(account.ProviderCodex, id))
		}
		if _, placed := store.Get("codex", chat); taken != places || placed != (places > 0) || len(provider.served()) != 1 {
			t.Errorf("%s, served by %v, takes %d places, want %d, and gives its chat an account: %v", path, provider.served(), taken, places, placed)
		}
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/selectacct"
)

// answered is what an agent gets of `sr` with args: both streams and the exit number.
func answered(t *testing.T, args ...string) (out, errOut string, exit int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if err := (srRunner{program: "sr", in: strings.NewReader(""), out: &stdout, errOut: &stderr}).run(t.Context(), args); err != nil {
		exit = commandExit(&stderr, "sr", err)
	}
	return stdout.String(), stderr.String(), exit
}

// toldBudget is what the daemon says of its accounts in a test. A command that fails does not wait for the page of them, so a read may
// still be under way as the next test begins: what reads stays the same function.
var toldBudget atomic.Pointer[proxy.BudgetReport]

func init() {
	otherwise := fetchBudget
	fetchBudget = func(r srRunner, ctx context.Context) (proxy.BudgetReport, bool, error) {
		if told := toldBudget.Load(); told != nil {
			return *told, true, nil
		}
		return otherwise(r, ctx)
	}
}

func budgetOf(t *testing.T, report proxy.BudgetReport) {
	toldBudget.Store(&report)
	t.Cleanup(func() { toldBudget.Store(nil) })
}

// askStatus is `sr status` with args, on a machine with one account and a box with
// two, under a daemon that says this of them.
func askStatus(t *testing.T, args ...string) (out, errOut string, exit int) {
	t.Helper()
	claude := func(id string, reset *accounts.ComplimentaryResetInfo) proxy.AccountUsageStatus {
		return proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{ID: id, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth},
			PlanType:           "max 20x",
			Windows:            claudeWindows(10, 25),
			Normalized:         fresh(),
			ComplimentaryReset: reset}
	}
	yes, no, one := true, false, 1
	held := func(usable *bool, why string) *accounts.ComplimentaryResetInfo {
		return &accounts.ComplimentaryResetInfo{Known: true, Available: true, Remaining: &one, UsableNow: usable, NotUsableWhy: why}
	}
	serveLocalDaemonUsage(t, []proxy.AccountUsageStatus{claude("chip-1", held(&yes, ""))}, true, nil)
	wasPeers := fetchLocalPeerView
	t.Cleanup(func() { fetchLocalPeerView = wasPeers })
	fetchLocalPeerView = func(srRunner, context.Context) ([]proxy.PeerUsageView, bool, error) {
		return []proxy.PeerUsageView{livePeer(t, "box", []proxy.AccountUsageStatus{claude("chip-4", held(&no, "only_at_usage_limit")), claude("chip-5", nil)})}, true, nil
	}
	budgetOf(t, proxy.BudgetReport{UnreadPeers: map[string]string{"box2": "timeout"}, Accounts: []proxy.BudgetedEntry{
		{Pool: "local", Provider: accounts.ProviderClaude, ID: "chip-1", Sessions: 6, Most: 16, TakesChats: true, Why: "loses 99% of a week in 17h, when its week rolls"},
		{Pool: "box", Provider: accounts.ProviderClaude, ID: "chip-4", Sessions: 5, Most: 1, Why: "its 5 chats are expected to use the 8% of a week it has left",
			Pace: &proxy.AccountPace{Spends: 0.03, Needs: 0.002, NeedsUntil: time.Date(2025, 12, 26, 5, 0, 0, 0, time.Local)}},
		{Pool: "box", Provider: accounts.ProviderCodex, ID: "codex-owner-1", Label: "code-3 [plus]", Why: "its 5-hour window is out, back in 3h54m"},
	}})
	return answered(t, append([]string{"status"}, args...)...)
}

// One line for each account, in the router's order, with its machine, its chats of
// the most it takes, whether it takes more, and the daemon's sentence.
func TestStatusWhy(t *testing.T) {
	out, _, exit := askStatus(t, "--why")
	want := "chip-1  this machine  6/16  yes  loses 99% of a week in 17h, when its week rolls\n" +
		"chip-4  box           5/1   no   its 5 chats are expected to use the 8% of a week it has left\n" +
		"\n" +
		"code-3  box           0/0   no   its 5-hour window is out, back in 3h54m\n" +
		"box2 is missing: timeout\n"
	if out != want || exit != 0 {
		t.Errorf("exit %d\n%s\nwant\n%s", exit, out, want)
	}
	out, _, exit = askStatus(t, "--json", "--why")
	var report proxy.BudgetReport
	if err := json.Unmarshal([]byte(out), &report); err != nil || exit != 0 || len(report.Accounts) != 3 || !report.Accounts[0].TakesChats || report.Accounts[1].Why == "" {
		t.Errorf("exit %d, %v: %s", exit, err, out)
	}
}

// The page of one account begins with what an agent asks first, and a no is an
// exit status of its own.
func TestStatusOfOneAccountAnswersFirst(t *testing.T) {
	for _, c := range []struct {
		name, begins string
		exit         int
	}{
		{"chip-1", "Takes new chats   yes: loses 99% of a week in 17h, when its week rolls\nIts saved reset   can be used now\n\n", 0},
		{"chip-4", "Takes new chats   no: its 5 chats are expected to use the 8% of a week it has left\nPace              spends 3.0% of a week an hour, needs 0.2% until 2025-12-26 05:00: nothing is lost\nIts saved reset   can't be used now: only at usage limit\n\n", 3},
		{"chip-5", "Takes new chats   not known: its daemon does not say\n\n", 0},
	} {
		out, _, exit := askStatus(t, c.name)
		if _, page, _ := strings.Cut(out, ")\n"); exit != c.exit || !strings.HasPrefix(out, c.begins) && !strings.HasPrefix(page, c.begins) {
			t.Errorf("%s: exit %d, want %d\n%s", c.name, exit, c.exit, out)
		}
	}
	var one srStatusAccountJSON
	out, _, exit := askStatus(t, "chip-4", "--json")
	if err := json.Unmarshal([]byte(out), &one); err != nil || exit != 3 || one.ID != "chip-4" || one.On != "box" || one.TakesChats == nil || *one.TakesChats ||
		*one.Chats != 5 || *one.Most != 1 || one.Why == "" || one.ResetUsableNow == nil || *one.ResetUsableNow || one.ResetNotUsableWhy != "only at usage limit" {
		t.Errorf("exit %d, %v: %s", exit, err, out)
	}
	var all srStatusJSON
	out, _, exit = askStatus(t, "--json")
	if err := json.Unmarshal([]byte(out), &all); err != nil || exit != 0 {
		t.Fatalf("exit %d, %v: %s", exit, err, out)
	}
	if mine := all.Providers["claude"].Accounts; len(mine) != 1 || mine[0].TakesChats == nil || !*mine[0].TakesChats || *mine[0].Chats != 6 || mine[0].ResetUsableNow == nil || !*mine[0].ResetUsableNow {
		t.Errorf("the account in the whole page: %s", out)
	}
}

// An account for pinned chats is not of the pool that the budget page lists, so its own verdict speaks for it.
func TestStatusOfAnAccountForPinnedChats(t *testing.T) {
	budgetOf(t, proxy.BudgetReport{})
	normalized := *fresh()
	normalized.NewSession = &selectacct.NewSessionVerdict{Reason: selectacct.VerdictPinOnly}
	serveLocalDaemonUsage(t, []proxy.AccountUsageStatus{{AccountStatus: proxy.AccountStatus{ID: "chip-2", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth},
		PlanType: "max 20x", Windows: claudeWindows(10, 25), Normalized: &normalized}}, true, nil)
	if out, errOut, exit := answered(t, "status", "chip-2"); !strings.Contains(out, "it is for pinned chats only") {
		t.Errorf("exit %d\n%s%s", exit, out, errOut)
	}
}

// What is asked wrongly is 2, and nothing is on the stream that a program reads.
func TestStatusAskedWronglyIsTwo(t *testing.T) {
	for _, args := range [][]string{{"nobody"}, {"chip", "--json"}, {"--why", "chip-1"}, {"--whyy"}, {"chip-1", "chip-4"}} {
		if out, errOut, exit := askStatus(t, args...); exit != 2 || out != "" || errOut == "" {
			t.Errorf("%v: exit %d\n%s%s", args, exit, out, errOut)
		}
	}
	if exit := commandExit(&bytes.Buffer{}, "sr", answerLost(errors.New("it may have landed"))); exit != 4 {
		t.Errorf("a reset whose answer is lost: exit %d", exit)
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
)

func paceReport(now time.Time) proxy.BudgetReport {
	names := func(n int) []string { return strings.Split(strings.Repeat("x ", n-1)+"x", " ") }
	return proxy.BudgetReport{Paces: []proxy.GroupPace{
		{Provider: accounts.ProviderClaude, Pools: []string{"local"}, HereOnly: true, Accounts: []string{"chip-1"},
			Spends: map[string]float64{"1h": 0.02, "6h": 0.01}, Needs: 0.055, NeedsUntil: now.Add(2 * time.Hour), Loses: 0.81},
		{Provider: accounts.ProviderClaude, Pools: []string{"box", "box2"}, Accounts: names(22),
			Spends: map[string]float64{"1h": 0.5, "6h": 0.45}, Needs: 0.26, NeedsUntil: now.Add(3 * time.Hour), Unmeasured: 2},
		{Provider: accounts.ProviderCodex, Pools: []string{"box", "box2", "local"}, Accounts: names(3),
			Spends: map[string]float64{"6h": 1.25}, Loses: 2.5},
		{Provider: accounts.ProviderCodex, Pools: []string{"local"}, HereOnly: true, Accounts: []string{"code-1"}, Unmeasured: 1},
	}}
}

// The lines at the foot of the plot: who reaches the accounts, what is spent and
// needed an hour, and what is lost.
func TestPlotSaysWhatIsLost(t *testing.T) {
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.Local)
	var out bytes.Buffer
	printPaces(&out, paceReport(now).Paces, now)
	want := "  chip-1, reached from this machine only          spends 1.0% of a week an hour, needs 5.5% until 14:00  loses 81% of a week\n" +
		"  22 Claude accounts on box and box2              spend 45% of a week an hour, need 26% until 15:00 (2 not measured yet)  lose nothing\n" +
		"  3 Codex accounts on box, box2 and this machine  spend 1.2 weeks an hour, need nothing  lose 2.5 weeks\n"
	if out.String() != want {
		t.Errorf("\n%s\nwant\n%s", out.String(), want)
	}
}

// The JSON has the groups, and what each provider's whole pool spends an hour.
func TestPlotJSONHasThePoolsSpending(t *testing.T) {
	was := fetchBudget
	t.Cleanup(func() { fetchBudget = was })
	report := paceReport(time.Now())
	fetchBudget = func(srRunner, context.Context) (proxy.BudgetReport, bool, error) { return report, true, nil }
	plot := func() (out bytes.Buffer, exit int) {
		var errOut bytes.Buffer
		runner := srRunner{program: "sr", out: &out, errOut: &errOut}
		if err := runner.plot(t.Context(), []string{"--json"}); err != nil {
			exit = commandExit(&errOut, "sr", err)
		}
		return out, exit
	}
	out, exit := plot()
	var got plotPaceJSON
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || exit != 0 || len(got.Groups) != 4 || len(got.Pool) != 2 {
		t.Fatalf("exit %d, %v: %s", exit, err, &out)
	}
	if claude := got.Pool[0]; claude.Provider != "claude" || claude.Accounts != 23 || math.Abs(claude.Spends["1h"]-0.52) > 1e-9 || math.Abs(claude.Spends["6h"]-0.46) > 1e-9 {
		t.Errorf("the pool: %+v", claude)
	}
	report.Paces = nil
	if out, exit := plot(); exit != 1 || out.Len() != 0 {
		t.Errorf("a daemon from before: exit %d, %s", exit, &out)
	}
}

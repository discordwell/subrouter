package main

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
)

// Programs read the groups in `sr plot --json`, and what each provider's whole pool spends an hour. A daemon from before that has no
// groups is a 1, and nothing on the stream that they read.
func TestPlotJSONHasThePoolsSpending(t *testing.T) {
	names := func(n int) []string { return strings.Split(strings.Repeat("x ", n-1)+"x", " ") }
	budgetOf(t, proxy.BudgetReport{Paces: []proxy.GroupPace{
		{Provider: accounts.ProviderClaude, Pools: []string{"local"}, HereOnly: true, Accounts: names(1), Spends: map[string]float64{"1h": 0.02, "6h": 0.01}},
		{Provider: accounts.ProviderClaude, Pools: []string{"box", "box2"}, Accounts: names(22), Spends: map[string]float64{"1h": 0.5, "6h": 0.45}, Unmeasured: 2},
		{Provider: accounts.ProviderCodex, Pools: []string{"box", "box2", "local"}, Accounts: names(3), Spends: map[string]float64{"6h": 1.25}},
		{Provider: accounts.ProviderCodex, Pools: []string{"local"}, HereOnly: true, Accounts: names(1), Unmeasured: 1},
	}})
	out, _, exit := answered(t, "plot", "--json")
	var got plotPaceJSON
	if err := json.Unmarshal([]byte(out), &got); err != nil || exit != 0 || len(got.Groups) != 4 || len(got.Pool) != 2 {
		t.Fatalf("exit %d, %v: %s", exit, err, out)
	}
	if claude := got.Pool[0]; claude.Provider != "claude" || claude.Accounts != 23 || math.Abs(claude.Spends["1h"]-0.52) > 1e-9 || math.Abs(claude.Spends["6h"]-0.46) > 1e-9 {
		t.Errorf("the pool: %+v", claude)
	}
	budgetOf(t, proxy.BudgetReport{})
	if out, _, exit := answered(t, "plot", "--json"); exit != 1 || out != "" {
		t.Errorf("a daemon from before: exit %d, %s", exit, out)
	}
}

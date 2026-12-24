package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
)

// What is lost at the pace of now, and what an hour would save it: `sr plot --json`,
// and one line of an account's page. The figures are the daemon's (budget.PaceOf).

// plotPaceJSON is `sr plot --json`. Weeks are of the provider's standard plan.
type plotPaceJSON struct {
	GeneratedAt time.Time         `json:"generated_at"`
	Pool        []poolSpendJSON   `json:"pool"`
	Groups      []proxy.GroupPace `json:"groups"`
}

// poolSpendJSON is what all accounts of a provider together spend an hour, over
// the last hour, six and 24.
type poolSpendJSON struct {
	Provider string             `json:"provider"`
	Accounts int                `json:"accounts"`
	Spends   map[string]float64 `json:"spends_per_hour"`
}

func plotPaceOf(report proxy.BudgetReport) plotPaceJSON {
	out := plotPaceJSON{GeneratedAt: report.GeneratedAt, Pool: []poolSpendJSON{}, Groups: report.Paces}
	for _, group := range report.Paces { // a provider's groups stand together
		if n := len(out.Pool); n == 0 || out.Pool[n-1].Provider != string(group.Provider) {
			out.Pool = append(out.Pool, poolSpendJSON{Provider: string(group.Provider), Spends: map[string]float64{}})
		}
		pool := &out.Pool[len(out.Pool)-1]
		pool.Accounts += len(group.Accounts)
		for window, spends := range group.Spends {
			pool.Spends[window] += spends
		}
	}
	return out
}

func (r srRunner) printPlotJSON(report proxy.BudgetReport, available bool, err error) error {
	if err != nil || !available {
		return r.noDaemonPage(err)
	}
	if len(report.Paces) == 0 {
		return errors.New("the daemon of this machine names no pace: it has no reading of a week yet, or is from before this build")
	}
	encoder := json.NewEncoder(r.out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(plotPaceOf(report))
}

// paceWords is the pace of one account. Its group is spent where budget is lost
// first, so an account that nobody spends now need lose nothing.
func paceWords(pace proxy.AccountPace, now time.Time) string {
	return fmt.Sprintf("spends %s an hour, needs %s: %s is lost", weekShare(pace.Spends), needWords(pace.Needs, pace.NeedsUntil, now), lossWords(pace.Loses))
}

func needWords(needs float64, until, now time.Time) string {
	if needs == 0 {
		return "nothing"
	}
	share, _, _ := strings.Cut(weekShare(needs), " of a week")
	return share + " until " + clockWords(until, now)
}

func lossWords(weeks float64) string {
	if weeks < 0.005 {
		return "nothing"
	}
	return weekShare(weeks)
}

// weekShare is a part of a week in percent, and more than one in weeks.
func weekShare(weeks float64) string {
	switch {
	case weeks >= 0.9995:
		return fmt.Sprintf("%.1f weeks", weeks)
	case weeks >= 0.0995:
		return fmt.Sprintf("%.0f%% of a week", 100*weeks)
	}
	return fmt.Sprintf("%.1f%% of a week", 100*weeks)
}

// bareName is a label without its plan, as the tables print it.
func bareName(label string) string {
	name, _, _ := strings.Cut(label, " [")
	return name
}

func providerWord(provider string) string { return strings.ToUpper(provider[:1]) + provider[1:] }

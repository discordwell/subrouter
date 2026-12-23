package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/mattn/go-runewidth"
)

// Why an account takes new chats, or does not: `sr status --why` for all of
// them, `sr status <account>` for one. The sentence is the daemon's, from its
// router's gate and its ranking together.

// fetchBudget reads the daemon's page of every account in the router's order. A
// variable so that no test of this package reaches the machine's real daemon.
var fetchBudget = func(r srRunner, ctx context.Context) (report proxy.BudgetReport, available bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, boxesPageBudget)
	defer cancel()
	available, err = r.daemonPage(ctx, proxy.BudgetPath, &report)
	return report, available, err
}

// budgetRead is that page, read beside the others. done closes once it is final.
type budgetRead struct {
	done    chan struct{}
	entries map[budgetKey]proxy.BudgetedEntry
}

type budgetKey struct {
	pool     string // "local", or a box's name
	provider accounts.Provider
	id       string
}

const localPool = "local"

func (r srRunner) startBudgetRead(ctx context.Context) *budgetRead {
	read := &budgetRead{done: make(chan struct{}), entries: map[budgetKey]proxy.BudgetedEntry{}}
	go func() {
		defer close(read.done)
		report, _, _ := fetchBudget(r, ctx)
		for _, entry := range report.Accounts {
			if report.Judged {
				read.entries[budgetKey{entry.Pool, entry.Provider, entry.ID}] = entry
			}
		}
	}()
	return read
}

// tell gives each row of a pool the daemon's word on it. For one that is not on
// the page, such as an account for pinned chats, its verdict alone speaks.
func (read *budgetRead) tell(pool string, rows []srUsageRow) {
	<-read.done
	for i := range rows {
		row := &rows[i]
		if entry, ok := read.entries[budgetKey{pool, usageProvider(*row), row.accountID}]; ok {
			row.budget = &entry
		} else if verdict := row.verdict; verdict != nil {
			row.budget = &proxy.BudgetedEntry{TakesChats: verdict.Eligible, Sessions: verdict.LiveSessions, Most: verdict.AllowedSessions}
			switch {
			case verdict.Reason == selectacct.VerdictPinOnly:
				row.budget.Why = "it is for pinned chats only"
			case !verdict.Eligible:
				row.budget.Why = verdictRefusalWords(verdict)
			}
		}
	}
}

func (r srRunner) statusWhy(ctx context.Context, asJSON bool) error {
	report, available, err := fetchBudget(r, ctx)
	if err != nil || !available || !report.Judged {
		return r.noDaemonPage(err)
	}
	if asJSON {
		encoder := json.NewEncoder(r.out)
		encoder.SetIndent("", "  ")
		return encoder.Encode(report)
	}
	colored := colorEnabled(r.out)
	if !report.Routing {
		fmt.Fprintln(r.out, style(colored, ansiYellow, "The older rules place new chats here, and not this order (SUBROUTER_BUDGET_ROUTING=0)."))
	}
	var table [][]string
	for _, entry := range report.Accounts {
		on, takes := entry.Pool, "no"
		if on == localPool {
			on = "this machine"
		}
		if entry.TakesChats {
			takes = "yes"
		}
		table = append(table, []string{bareName(cmp.Or(entry.Label, entry.ID)), on, fmt.Sprintf("%d/%d", entry.Sessions, entry.Most), takes, entry.Why})
	}
	widths := make([]int, 4)
	for _, row := range table {
		for i := range widths {
			widths[i] = max(widths[i], runewidth.StringWidth(row[i]))
		}
	}
	for i, row := range table {
		if i > 0 && report.Accounts[i].Provider != report.Accounts[i-1].Provider {
			fmt.Fprintln(r.out)
		}
		for j, width := range widths {
			fmt.Fprint(r.out, pad(row[j], width)+"  ")
		}
		fmt.Fprintln(r.out, row[4])
	}
	for _, box := range slices.Sorted(maps.Keys(report.UnreadPeers)) {
		fmt.Fprintln(r.out, style(colored, ansiRed, box+" is missing: "+report.UnreadPeers[box]))
	}
	return nil
}

// printAnswers is what an agent asks of one account first: does it take chats, and
// can its saved reset be used now.
func (r srRunner) printAnswers(row srUsageRow) {
	line := func(question, answer string) { fmt.Fprintln(r.out, pad(question, 18)+answer) }
	switch {
	case row.budget == nil:
		line("Takes new chats", "not known: its daemon does not say")
	case row.budget.TakesChats:
		line("Takes new chats", strings.TrimSuffix("yes: "+row.budget.Why, ": "))
	default:
		line("Takes new chats", "no: "+row.budget.Why)
	}
	if row.budget != nil && row.budget.Pace != nil {
		line("Pace", paceWords(*row.budget.Pace, time.Now()))
	}
	if usable, why, known := resetUsableNow(row); known {
		answer := "can be used now"
		if !usable {
			answer = "can't be used now: " + why
		}
		line("Its saved reset", answer)
	} else if why != "" {
		line("Its saved reset", why)
	}
}

// resetUsableNow is whether a claim by hand would be let through now. known is
// false when nobody can say, with why, and when there is no reset, without.
func resetUsableNow(row srUsageRow) (usable bool, why string, known bool) {
	info := row.complimentaryReset
	switch {
	case info == nil:
		return false, "", false
	case usageProvider(row) == accounts.ProviderCodex:
		has := complimentaryResetRemaining(info) > 0
		return has, "", has // a credit is good at any time
	case !info.Known:
		return false, "not known: its usage page was not read yet", false
	case info.Remaining == nil || *info.Remaining <= 0:
		return false, "", false
	case info.UsableNow == nil:
		return false, "not known: the provider does not say", false
	}
	return *info.UsableNow, cmp.Or(strings.ReplaceAll(info.NotUsableWhy, "_", " "), "the provider gives no reason"), true
}

// errTakesNoChats is the answer no.
var errTakesNoChats = quietFailure{what: "sr status: the account takes no new chats", code: 3}

func (row srUsageRow) answer() error {
	if row.budget != nil && !row.budget.TakesChats {
		return errTakesNoChats
	}
	return nil
}

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/mattn/go-runewidth"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/ledger"
	"github.com/discordwell/subrouter/internal/proxy"
)

// `sr stats`: what each account gave, what was used of it, what was lost and why, and what it would have cost at the API. The
// owner, 2026-12-27: "I would like to see stats on account efficiency re: Claude & Codex". The figures are the ledgers' of
// this machine's daemon and of its boxes (internal/ledger).

const (
	statsResets = 12 // the newest
	statsNameTo = 28
	statsTime   = "Jan _2 15:04"
)

func (r srRunner) stats(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("sr stats", flag.ContinueOnError)
	flags.SetOutput(r.errOut)
	weeks := flags.Int("weeks", 12, "how many weeks to look back")
	asJSON := flags.Bool("json", false, "print the figures as JSON")
	named, err := parseFlagsAnywhere(flags, args)
	if err == nil && (len(named) > 1 || *weeks < 1) {
		err = errors.New("usage: sr stats [<account>] [--weeks N] [--json]")
	}
	if err != nil {
		return askedWrongly(err)
	}
	ctx, cancel := context.WithTimeout(ctx, boxesPageBudget)
	defer cancel()
	var page ledger.Page
	available, err := r.daemonPage(ctx, fmt.Sprintf("%s?boxes=1&weeks=%d", proxy.AccountLedgerPath, *weeks), &page)
	if err != nil || !available {
		return r.noDaemonPage(err)
	}
	report := ledger.ReportOf(page, nil)
	if len(named) == 1 {
		found, all := matchingNames(report, named[0])
		if len(found) == 0 {
			return askedWrongly(fmt.Errorf("the ledger has no account %s. It has %s", named[0], strings.Join(all, ", ")))
		}
		if slices.ContainsFunc(found, func(name string) bool { return !strings.EqualFold(name, found[0]) }) { // one name at two providers is one answer
			return askedWrongly(fmt.Errorf("%d accounts match %s: %s", len(found), named[0], strings.Join(found, ", ")))
		}
		report = ledger.ReportOf(page, func(name string) bool { return slices.Contains(found, name) })
	}
	if *asJSON {
		encoder := json.NewEncoder(r.out)
		encoder.SetIndent("", "  ")
		return encoder.Encode(report)
	}
	r.printStats(report, len(named) == 1)
	return nil
}

// matchingNames is every account that selector names in full, in any case, or without one every account whose name has it
// as a part, and all that there are.
func matchingNames(report ledger.Report, selector string) (found, all []string) {
	var parts []string
	for _, pool := range report.Pools {
		for _, account := range pool.Accounts {
			all = append(all, account.Name)
			if strings.EqualFold(account.Name, selector) || strings.EqualFold(bareName(account.Name), selector) {
				found = append(found, account.Name)
			} else if strings.Contains(strings.ToLower(account.Name), strings.ToLower(selector)) {
				parts = append(parts, account.Name)
			}
		}
	}
	if len(found) == 0 {
		found = parts
	}
	return found, all
}

func (r srRunner) printStats(report ledger.Report, one bool) {
	title := func(text string) string { return style(colorEnabled(r.out), ansiBold, text) }
	say := func(label, format string, values ...any) {
		fmt.Fprintf(r.out, "  %-15s  %s\n", label, fmt.Sprintf(format, values...))
	}
	from := report.From.Local().Format("Jan 2")
	if report.Begins {
		from += ", when the ledger begins,"
	}
	if len(report.Pools) == 0 {
		fmt.Fprintln(r.out, "The ledger has nothing yet. It begins with the first week that is read, and with the first whole day of turns.")
	}
	for _, pool := range report.Pools {
		pool.Accounts = slices.DeleteFunc(pool.Accounts, func(a *ledger.Account) bool {
			return !one && a.Given == 0 && a.Idle < 0.05 && a.Open.Weeks == 0 && a.Average.Tokens() == 0
		})
		of := fmt.Sprintf("%d accounts", len(pool.Accounts))
		switch len(pool.Accounts) {
		case 0:
			continue
		case 1:
			of = bareName(pool.Accounts[0].Name)
		}
		fmt.Fprintf(r.out, "%s · from %s to %s\n", title(providerWord(pool.Provider)+" · "+of), from, report.To.Local().Format("Jan 2"))
		if pool.Given > 0 {
			say("given", "%s weekly budgets", amount(pool.Given))
			say("used", "%s of them, %s. That is %s of what the plans alone would have given", amount(pool.Used), percent(pool.Used/pool.Given), percent(pool.Used/pool.Weeks))
			if used := parts(pool.UsedOf, "of the plans' own weeks", "of surprise resets", "of saved resets"); strings.Contains(used, ",") {
				say("", "%s", used)
			}
			if lost := parts(pool.Lost, "to weeks that rolled", "to surprise resets", "to saved resets used early"); lost != "" {
				say("lost", "%s", lost)
			}
		}
		if pool.Idle >= 0.05 {
			say("never begun", "%s weeks. Of all that there was to have, %s was used", amount(pool.Idle), percent(pool.Used/(pool.Given+pool.Idle)))
		}
		if open := pool.Open; open.Weeks > 0 {
			next := ""
			if !open.Roll.IsZero() {
				next = ". The next rolls " + open.Roll.Local().Format("Jan 2 15:04")
			}
			say("open now", "%s, %s used%s", counted(open.Weeks, "week"), percent(open.Used/float64(open.Weeks)), next)
		}
		if n := len(pool.Resets); n > 0 {
			fmt.Fprintln(r.out)
			say("surprise resets", "one reached each account every %.1f days on average, with %s of it used", pool.Weeks*7/float64(pool.Cut), percent(1-pool.Lost[ledger.Surprise]/float64(pool.Cut)))
			for _, reset := range pool.Resets[max(0, n-statsResets):] {
				if len(pool.Accounts) > 1 { // of one account the budgets below say it, or the average is enough
					say("", "%s  %s, %s used", reset.At.Local().Format(statsTime), counted(reset.Accounts, "account"), percent(reset.Used))
				}
			}
		}
		if len(pool.Worth) > 0 {
			fmt.Fprintln(r.out)
			for i, worth := range pool.Worth {
				label := "a week is worth"
				if i > 0 {
					label = ""
				}
				say(label, "%s", worthWords(accounts.Provider(pool.Provider), worth))
			}
			if slices.ContainsFunc(pool.Worth, func(worth ledger.Worth) bool { return worth.LeftOut > 0 }) {
				say("", "left out are budgets that work outside subrouter used too")
			}
		}
		fmt.Fprintln(r.out)
		r.printSpend(pool.Figures)
		if one {
			r.printBudgets(pool)
		} else if len(pool.Accounts) > 1 {
			r.printAccounts(pool)
		}
	}
	for _, missing := range report.Missing {
		fmt.Fprintf(r.out, "%s.\n", missing)
	}
	if len(report.Unpriced) > 0 {
		fmt.Fprintf(r.out, "Counted without a cost, for want of a list price: %s\n", strings.Join(report.Unpriced, ", "))
	}
}

func worthWords(provider accounts.Provider, worth ledger.Worth) string {
	what := fmt.Sprintf("%s, %s: ", cmp.Or(planLabel(provider, worth.Plan), "plan not known"), worth.Model)
	left := ""
	if worth.LeftOut > 0 {
		left = fmt.Sprintf(", %d left out", worth.LeftOut)
	}
	if worth.LeftOut >= worth.Budgets {
		return what + fmt.Sprintf("not known, %d of %d left out", worth.LeftOut, worth.LeftOut+worth.Budgets)
	}
	if worth.Budgets == 1 {
		return what + fmt.Sprintf("%s (1 budget%s)", dollars(worth.Median), left)
	}
	return what + fmt.Sprintf("%s (%s to %s, %d budgets%s)", dollars(worth.Median), dollars(worth.Least), dollars(worth.Most), worth.Budgets, left)
}

// printSpend is the tokens of a week by kind and what they cost at the API, on average and in the last seven days.
func (r srRunner) printSpend(f ledger.Figures) {
	both := []ledger.Spend{f.Average, f.Last}
	if f.Average.Tokens() == 0 {
		return
	}
	rows := [][]string{{"tokens and their price at the API", "a week", "", "last 7 days", ""}}
	row := func(label string, of func(ledger.Spend) (tokens, usd float64)) {
		cells, any := []string{label}, false
		for _, spend := range both {
			tokens, usd := of(spend)
			amount, price := "", ""
			if tokens > 0 {
				amount = tokenFigure(int64(tokens))
			}
			if tokens > 0 || usd >= 0.005 {
				price, any = dollars(usd), true
			}
			cells = append(cells, amount, price)
		}
		if any {
			rows = append(rows, cells)
		}
	}
	row("read from the cache", func(s ledger.Spend) (float64, float64) { return s.Read, s.USD.Read })
	row("written to the cache", func(s ledger.Spend) (float64, float64) { return s.Write, s.USD.Write })
	row("new input", func(s ledger.Spend) (float64, float64) { return s.New, s.USD.New })
	row("output", func(s ledger.Spend) (float64, float64) { return s.Output, s.USD.Output })
	row("all", func(s ledger.Spend) (float64, float64) { return s.Tokens(), s.USD.Total })
	row("  lost as subrouter moved a chat", func(s ledger.Spend) (float64, float64) { return 0, s.Switched })
	row("  lost as a chat's cache ran out", func(s ledger.Spend) (float64, float64) { return 0, s.Expired })
	figureTable{rows: rows}.print(r.out)
}

func (r srRunner) printAccounts(pool *ledger.Pool) {
	rows := [][]string{{"account", "given", "used", "", "lost to resets", "rolled", "own", "idle", "a week", ""}}
	for _, account := range pool.Accounts {
		cells := []string{runewidth.Truncate(bareName(account.Name), statsNameTo, "…"), "", "", "", "", "", "", "", "", ""}
		if account.Given > 0 {
			cells[1], cells[2], cells[3] = amount(account.Given), amount(account.Used), percent(account.Used/account.Given)
		}
		for i, lost := range []float64{account.Lost[ledger.Surprise], account.Lost[ledger.Rolled], account.Lost[ledger.Own], account.Idle} {
			if lost >= 0.05 {
				cells[4+i] = amount(lost)
			}
		}
		if tokens := account.Average.Tokens(); tokens > 0 {
			cells[8], cells[9] = tokenFigure(int64(tokens)), dollars(account.Average.USD.Total)
		}
		rows = append(rows, cells)
	}
	figureTable{rows: rows}.print(r.out)
}

func (r srRunner) printBudgets(pool *ledger.Pool) {
	ended := map[ledger.End]string{ledger.Rolled: "the week rolled", ledger.Surprise: "a surprise reset", ledger.Own: "a saved reset",
		ledger.Unseen: "not seen, it left this pool", ledger.Open: "still open"}
	rows := [][]string{{"budget", "until", "used", "ended by", "at the API"}}
	for _, account := range pool.Accounts {
		for _, b := range account.Budgets {
			if b.Given == 0 {
				continue
			}
			from, usd := time.Unix(b.From, 0).Local().Format(statsTime), ""
			if b.First {
				from = "before " + from
			}
			if value, _, _ := b.Value(); value >= 0.005 {
				usd = dollars(value)
			}
			used := percent(b.Used / b.Given)
			if b.Given > 1 {
				used = fmt.Sprintf("%s of %.2f", amount(b.Used), b.Given)
			}
			rows = append(rows, []string{from, time.Unix(b.To, 0).Local().Format(statsTime), used, ended[b.End], usd})
		}
	}
	figureTable{rows: rows}.print(r.out)
}

// parts is what of each kind is more than nothing: "2.3 of the plans' own weeks, 14.6 of surprise resets".
func parts(of map[ledger.End]float64, rolled, surprise, own string) string {
	var out []string
	for _, kind := range []struct {
		end   ledger.End
		words string
	}{{ledger.Surprise, surprise}, {ledger.Rolled, rolled}, {ledger.Own, own}} {
		if of[kind.end] >= 0.05 {
			out = append(out, amount(of[kind.end])+" "+kind.words)
		}
	}
	return strings.Join(out, ", ")
}

// amount is a number of budgets to a tenth, and a whole one without it.
func amount(v float64) string {
	return strings.TrimSuffix(fmt.Sprintf("%.1f", v), ".0")
}

// dollars is a list price without the cents from ten dollars on.
func dollars(usd float64) string {
	if usd < 10 {
		return listPrice(usd)
	}
	return strings.TrimSuffix(listPrice(math.Round(usd)), ".00")
}

func percent(share float64) string {
	if math.IsNaN(share) || math.IsInf(share, 0) {
		return "none"
	}
	return fmt.Sprintf("%.0f%%", 100*share)
}

func counted(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

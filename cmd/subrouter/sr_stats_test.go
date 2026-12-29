package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-runewidth"

	"github.com/discordwell/subrouter/internal/ledger"
)

// statsWorld is six weeks of made-up accounts: three of Codex on this machine and two of Claude on a box, while a second box
// is silent.
func statsWorld() ledger.Page {
	const hour, day, week = int64(3600), int64(24 * 3600), int64(7 * 24 * 3600)
	to := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC).Unix()
	from := to - 6*week
	line := func(provider, account string, b ledger.Budget) ledger.Line {
		return ledger.Line{Provider: provider, Account: account, Budget: &b}
	}
	page := ledger.Page{From: from, To: to, Began: from + 2*day, Names: []ledger.Name{
		{Of: ledger.Of{Provider: "codex", Account: "alpha@example.com"}, Label: "alpha@example.com [plus]", Plan: "plus"},
		{Of: ledger.Of{Provider: "codex", Account: "bravo"}, Label: "bravo", Plan: "plus"},
		{Of: ledger.Of{Provider: "codex", Account: "charlie"}, Label: "charlie-has-a-very-long-name@example.com", Plan: "pro"}}}
	for i, account := range []string{"alpha@example.com", "bravo", "charlie"} {
		size := int64(1 + 18*(i/2))
		for n, b := range []struct {
			from, to, used float64
			end            ledger.End
		}{{2, 5, 0.6, ledger.Rolled}, {5, 9.5, 0.2, ledger.Surprise}, {9.5, 16.5, 0.95, ledger.Rolled}, {16.5, 20, 1, ledger.Own},
			{20, 26, 0.9, ledger.Surprise}, {27, 33.1, 0.1, ledger.Surprise}, {33.1, 40.1, 0.75, ledger.Rolled}, {40.1, 42.1, 0.25, ledger.Open}} {
			at := func(days float64) int64 { return from + int64(days*float64(day)) + int64(i)*hour }
			millions := int64(b.used * 14 * float64(size))
			if i == 1 && n == 2 { // bravo was used elsewhere in this week
				millions = 1
			}
			plan := map[bool]string{true: "pro", false: "plus"}[i == 2]
			page.Lines = append(page.Lines, line("codex", account, ledger.Budget{From: at(b.from), To: at(b.to), Given: 1, Used: b.used, End: b.end, First: n == 0,
				Roll: at(b.from) + week, Plan: plan, Did: map[string]ledger.Tokens{"gpt-6.3-astra": {New: millions * 1e6}}}))
		}
		page.Lines = append(page.Lines, line("codex", account, ledger.Budget{From: from + 26*day, To: from + 27*day, End: ledger.Idle}))
		for n := range int64(6) {
			page.Lines = append(page.Lines, ledger.Line{Provider: "codex", Account: account, Day: &ledger.Day{
				Date: time.Unix(from+n*week+2*day, 0).UTC().Format(time.DateOnly), Model: "gpt-6.3-astra", Turns: 100,
				Tokens: ledger.Tokens{New: size * (5 + n) * 1e6, Read: size * 90e6, Output: size * 4e5, Switched: size * 2e5}}})
		}
	}
	box := ledger.Page{Box: "box", From: from, To: to, Began: from + 20*day, Names: []ledger.Name{{Of: ledger.Of{Provider: "claude", Account: "delta"}, Label: "delta", Plan: "max 20x"},
		{Of: ledger.Of{Provider: "claude", Account: "echo"}, Label: "echo", Plan: "max 20x"}}}
	for i, account := range []string{"delta", "echo"} {
		for n := range int64(3) {
			start := from + (20+7*n)*day + int64(i)*hour
			used := 0.98 - 0.3*float64(i)
			box.Lines = append(box.Lines, line("claude", account, ledger.Budget{From: start, To: start + week, Given: 1.5, Used: used + 0.5, End: ledger.Rolled, Roll: start + week, Plan: "max 20x",
				Did: map[string]ledger.Tokens{"claude-opus-5-5": {Read: 4e9, Write1h: 1e8, Output: 1e7}}}),
				ledger.Line{Provider: "claude", Account: account, Day: &ledger.Day{Date: time.Unix(start, 0).UTC().Format(time.DateOnly), Model: "claude-opus-5-5", Turns: 900,
					Tokens: ledger.Tokens{Read: 4e9, Write1h: 1e8, Output: 1e7, New: 1e6, Switched: 1e6, Expired: 2e7}}},
				ledger.Line{Provider: "claude", Account: account, Day: &ledger.Day{Date: time.Unix(start, 0).UTC().Format(time.DateOnly), Model: "claude-next-6", Turns: 1, Tokens: ledger.Tokens{Read: 100}}})
		}
	}
	page.Boxes = []ledger.Page{box, {Box: "attic", Unread: "dial tcp: i/o timeout"}}
	return page
}

func ledgerPage(t *testing.T, page ledger.Page) *daemonPages {
	t.Helper()
	body, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	return &daemonPages{ledger: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }}
}

// `sr stats` as the person reads it, on 100 columns (the owner, 2026-12-27), and one account's page.
func TestStatsSayWhatEachAccountGave(t *testing.T) {
	previous := time.Local
	time.Local = time.FixedZone("MST", -7*3600)
	t.Cleanup(func() { time.Local = previous })
	for name, args := range map[string][]string{"sr_stats.golden": {"stats"}, "sr_stats_account.golden": {"stats", "ALPHA", "--weeks", "6"}} {
		runner, out := statusMachine(t)
		daemon := ledgerPage(t, statsWorld())
		daemon.serve(t)
		if err := runner.run(t.Context(), args); err != nil {
			t.Fatal(err)
		}
		if weeks := map[bool]string{true: "weeks=6", false: "weeks=12"}[len(args) > 1]; !strings.Contains(strings.Join(daemon.asked, " "), "boxes=1&"+weeks) {
			t.Errorf("sr asked %q, want the boxes too and %s", daemon.asked, weeks)
		}
		golden := filepath.Join("testdata", name)
		if os.Getenv("UPDATE_GOLDEN") != "" {
			if err := os.WriteFile(golden, out.Bytes(), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(golden)
		if err != nil || out.String() != string(want) {
			t.Errorf("%v: %v, and it prints\n%s\nwant\n%s", args, err, out, want)
		}
		for line := range strings.Lines(out.String()) {
			if width := runewidth.StringWidth(strings.TrimSpace(line)); width > 98 {
				t.Errorf("a line of %d columns: %s", width, line)
			}
		}
	}
}

// The coordinator, 2026-12-27: "let the first screen for a person with one or two accounts be short: a line that is nothing
// but zeros is left out."
func TestStatsOfOneNewAccountAreShort(t *testing.T) {
	page := statsWorld()
	page.Boxes, page.Names = nil, nil
	page.Lines = []ledger.Line{page.Lines[7]} // the week that runs
	runner, out := statusMachine(t)
	ledgerPage(t, page).serve(t)
	if err := runner.run(t.Context(), []string{"stats"}); err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(strings.TrimSpace(out.String()), "\n") + 1; lines != 2 || !strings.Contains(out.String(), "1 week, 25% used") {
		t.Errorf("a person with one week begun reads %d lines:\n%s\nwant the title and the week that is open", lines, out)
	}
}

func TestStatsSayWhatTheyCannotShow(t *testing.T) {
	// One name at two providers is one answer, but not with a longer name beside it.
	twoWorks := ledger.Page{From: 1765900000, To: 1766900000, Began: 1765900000}
	for _, of := range []ledger.Of{{Provider: "codex", Account: "work"}, {Provider: "claude", Account: "work"}, {Provider: "claude", Account: "work-two"}} {
		twoWorks.Lines = append(twoWorks.Lines, ledger.Line{Provider: of.Provider, Account: of.Account, Budget: &ledger.Budget{From: 1766000000, To: 1766500000, Given: 1, Used: .5, End: ledger.Rolled}})
	}
	for _, test := range []struct {
		args   []string
		daemon *daemonPages
		want   string
	}{
		{[]string{"stats", "zulu"}, ledgerPage(t, statsWorld()), "no account zulu. It has"},
		{[]string{"stats", "a"}, ledgerPage(t, statsWorld()), "accounts match a: "},
		{[]string{"stats", "wor"}, ledgerPage(t, twoWorks), "3 accounts match wor: "},
		{[]string{"stats", "--weeks", "0"}, ledgerPage(t, statsWorld()), "usage: sr stats"},
		{[]string{"stats"}, &daemonPages{}, "older build"},
	} {
		runner, _ := statusMachine(t)
		test.daemon.serve(t)
		if err := runner.run(t.Context(), test.args); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("sr %s says %v, want %q in it", strings.Join(test.args, " "), err, test.want)
		}
	}
}

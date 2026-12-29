package ledger

import (
	"math"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/models"
)

const (
	hour = int64(3600)
	zero = int64(1764547200) // 2025-12-01, a Monday
)

func budget(account string, from, to int64, used float64, end End, dollars int64) Line {
	return Line{Provider: "codex", Account: account, Budget: &Budget{From: zero + from*hour, To: zero + to*hour, Given: 1, Used: used, End: end, Roll: zero + from*hour + week, Plan: "plus",
		Did: map[string]Tokens{"gpt-6.3-astra": {New: dollars * 125_000}}}}
}

func first(l Line) Line {
	l.First = true
	return l
}

func reported(t *testing.T, page Page) *Pool {
	t.Helper()
	page.To = zero + 12*week
	report := ReportOf(page, nil)
	if len(report.Pools) != 1 {
		t.Fatalf("%d pools, want one", len(report.Pools))
	}
	return report.Pools[0]
}

func close(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// An account's history may lie on several daemons (found in the records of November and December 2026): what two of them
// saw counts once, and a week in the middle of which the account went from one to the other is one week.
func TestAnAccountOnTwoDaemonsHasOneRowOfBudgets(t *testing.T) {
	left := budget("alpha", 168, 200, 0.3, Unseen, 30)
	came := first(budget("alpha@example.com", 210, 336, 0.8, Rolled, 40))
	came.Roll = left.Roll
	pool := reported(t, Page{
		Names: []Name{{Of: Of{"codex", "alpha"}, Label: "Alpha"}},
		Lines: []Line{budget("alpha", 0, 168, 0.5, Rolled, 50), left, first(budget("alpha", 400, 400, 0.1, Unseen, 0))},
		Boxes: []Page{{Box: "box", Names: []Name{{Of: Of{"codex", "alpha@example.com"}, Label: "Alpha"}},
			Lines: []Line{budget("alpha@example.com", 0, 168, 0.5, Rolled, 5), came, budget("alpha@example.com", 336, 504, 1, Rolled, 100)}}},
	})
	if len(pool.Accounts) != 1 || !close(pool.Given, 3) || !close(pool.Used, 2.3) || !close(pool.Lost[Rolled], 0.7) || !close(pool.Weeks, 3) {
		t.Errorf("%d accounts, given %v, used %v, lost %v in %v weeks; want one with 3 budgets, 2.3 used and 0.7 rolled in 3 weeks",
			len(pool.Accounts), pool.Given, pool.Used, pool.Lost, pool.Weeks)
	}
	// What each daemon served counts: 55 dollars at 50%, 70 at 80%, 100 at 100%.
	if worth := pool.Worth[0]; worth.Budgets != 3 || !close(worth.Least, 87.5) || !close(worth.Median, 100) || !close(worth.Most, 110) {
		t.Errorf("a week is worth %+v, want 87.5 to 110", worth)
	}
}

// The coordinator, 2026-12-27: "Work outside subrouter makes a budget look cheap ... leave it out ... and say how many were
// left out."
func TestABudgetThatWasUsedOutsideSaysNothingOfAWeeksWorth(t *testing.T) {
	pool := reported(t, Page{Lines: []Line{
		budget("a", 0, 168, 1, Rolled, 90), budget("a", 168, 336, 0.5, Rolled, 50), budget("a", 336, 504, 1, Rolled, 110),
		budget("b", 0, 168, 1, Rolled, 10),
		budget("b", 168, 336, 0.39, Rolled, 39), // too little of it was used to tell
	}})
	if worth := pool.Worth[0]; worth.LeftOut != 1 || worth.Budgets != 3 || !close(worth.Median, 100) || !close(worth.Least, 90) || !close(worth.Most, 110) {
		t.Errorf("a week is worth %+v, want 90 to 110 by three budgets, and one left out", worth)
	}
}

// The owner, 2026-12-27: "If I have low usage and then they reset my account, I kind of want it compared to if I'm absolutely
// slamming it and I get a reset at the perfect time."
func TestASurpriseResetIsOneLineForAllAccountsThatItReached(t *testing.T) {
	pool := reported(t, Page{Lines: []Line{
		budget("a", 0, 50, 0.1, Surprise, 1), budget("b", 0, 52, 0.5, Surprise, 1),
		budget("a", 50, 100, 1, Surprise, 1), budget("b", 52, 103, 0.8, Surprise, 1),
		budget("a", 100, 104, 0, Surprise, 1), // so soon after, and yet another one
		budget("a", 104, 272, 0.6, Rolled, 1),
	}})
	want := []Reset{{time.Unix(zero+50*hour, 0), 2, 0.3}, {time.Unix(zero+100*hour, 0), 2, 0.9}, {time.Unix(zero+104*hour, 0), 1, 0}}
	for i, reset := range pool.Resets {
		if len(pool.Resets) != len(want) || !reset.At.Equal(want[i].At) || reset.Accounts != want[i].Accounts || !close(reset.Used, want[i].Used) {
			t.Fatalf("the resets are %+v, want %+v", pool.Resets, want)
		}
	}
	// What was used of the weeks that the resets gave, and of the plan's own.
	if !close(pool.UsedOf[Surprise], 2.4) || !close(pool.UsedOf[Rolled], 0.6) || pool.Cut != 5 {
		t.Errorf("used %v, cut %d times; want 2.4 of surprise resets and 0.6 of the plan's weeks, and 5", pool.UsedOf, pool.Cut)
	}
}

// A page of a year has to cross a thin line, so a week is one line for each model, and two where its price changed.
func TestAPageAddsUpTheDaysOfAWeekAtEachDaysPrice(t *testing.T) {
	at := func(date, model string) Line {
		return Line{Provider: "claude", Account: "a", Day: &Day{Date: date, Model: model, Turns: 1, Tokens: Tokens{Read: 1e6}}}
	}
	now := time.Date(2026, 10, 11, 0, 30, 0, 0, time.UTC) // half an hour into the 11th, so the 10th is not whole
	page := PageOf([]Line{at("2026-09-01", "claude-opus-5-5"), at("2026-10-04", "claude-sonnet-5-5"), at("2026-10-05", "claude-sonnet-5-5"), at("2026-10-07", "claude-sonnet-5-5"),
		at("2026-10-09", "claude-sonnet-5-5"), at("2026-10-10", "claude-sonnet-5-5")}, 1, now)
	if len(page.Lines) != 2 || page.Lines[0].Turns != 2 || page.Lines[1].Turns != 2 {
		t.Fatalf("the page has %d lines, want one for October 4 and 5 and one from the 7th on", len(page.Lines))
	}
	before, _, _ := models.PriceOn("claude-sonnet-5-5", "2026-10-05")
	after, _, _ := models.PriceOn("claude-sonnet-5-5", "2026-10-07")
	if last := ReportOf(page, nil).Pools[0].Last.USD.Total; before == after || !close(last, 2*before.Read+2*after.Read) {
		t.Errorf("the week cost %v, want each day at its own price: %v, then %v", last, before.Read, after.Read)
	}
}

package burnpace

import (
	"flag"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// thursday0701 is the clock of every page: only "Thu 07:01" and the names of the days depend on it.
var thursday0701 = time.Date(2026, 11, 19, 7, 1, 0, 0, time.FixedZone("page", -6*3600))

// claude and codex are an account that was read, with one week.
func claude(id string, usedPercent, resetHours float64) Row {
	return row("claude", id, week("7d", usedPercent, resetHours))
}

func codex(id string, usedPercent, resetHours float64) Row {
	return row("codex", id, week("primary", usedPercent, resetHours))
}

func row(provider, id string, windows ...Window) Row {
	return Row{Provider: provider, ID: id, AuthMode: "oauth", AuthChecked: true, AuthValid: true, Windows: windows}
}

func week(name string, usedPercent, resetHours float64) Window {
	return Window{Name: name, UsedPercent: usedPercent, LimitSeconds: weekSeconds, ResetAfterSeconds: int64(math.Round(resetHours * 3600))}
}

// sized is a row of a plan whose week is so many times the usual one.
func sized(times float64, r Row) Row {
	r.Size = times
	return r
}

// unread is a row that the daemon's sweep never reached, and cut one that it did not reach again.
func unread(provider, id string) Row { return cut(Row{Provider: provider, ID: id, AuthMode: "oauth"}) }

func cut(r Row) Row {
	r.SweepCut = true
	return r
}

// pages say each line of the read-out once. Each stands in testdata/ref as a person sees it.
func pages() map[string]Snapshot {
	const timeout = "dial tcp 203.0.113.7:31416: i/o timeout"
	ago := func(d time.Duration) time.Time { return thursday0701.Add(-d) }
	var nobody []Row
	for i := range 12 {
		nobody = append(nobody, unread("claude", fmt.Sprintf("cut-%d", i)))
	}
	return map[string]Snapshot{
		"who-is-left-out": {Local: Answered(
			claude("l-one", 50, 40),
			claude("l-two", 30, 100),
			unread("claude", "cut-new"),
			Row{Provider: "claude", ID: "cut-old", AuthMode: "oauth", AuthChecked: true, Error: "context deadline exceeded"},
			// Its login has ended, and what was read of its week before that does not count.
			Row{Provider: "claude", ID: "dead-one", AuthMode: "oauth", AuthChecked: true, Error: "invalid_grant", Windows: claude("dead-one", 40, 60).Windows},
			row("codex", "five-hour-only", Window{Name: "primary", LimitSeconds: 18000, ResetAfterSeconds: 900}),
			Row{Provider: "codex", ID: "key-row", AuthMode: "apikey"},
			Row{Provider: "kimi", ID: "kimi", SweepCut: true},
			unread("codex", "shared-codex"),
		), Boxes: []Box{BoxCurrent("home", time.Time{}, claude("b-one", 60, 30), claude("b-two", 20, 120), codex("shared-codex", 90, 150))}},
		"how-each-box-stands": {Local: Answered(claude("l-one", 50, 40), cut(claude("l-two", 30, 100)), codex("shared-codex", 10, 90)), Boxes: []Box{
			BoxLastGood("home", ago(5*time.Second), timeout, claude("b-one", 60, 30), codex("shared-codex", 10, 90)),
			BoxLastGood("attic", ago(6*time.Hour), timeout, claude("a-one", 95, 1)),
			BoxCurrent("cellar", ago(10*time.Minute), claude("c-one", 60, 0.1), claude("c-two", 20, 3), claude("l-one", 90, 40)),
			BoxBodiless("barn", "dial tcp: connection refused"),
		}},
		// The owner, 2027-01-01: a large plan that is hardly used has to pull the pace of its pool down. Google's week has no end
		// before its first use.
		"plans-of-two-sizes": {Local: Answered(sized(15, codex("large", 5, 100)), codex("small-one", 80, 100), codex("small-two", 70, 100),
			row("google", "google:agy", week("gemini-weekly", 20, 84)), row("google", "google:new", week("gemini-weekly", 0, 0)))},
		// Its ceiling goes up to 168× at its roll, and the page had a line for each half (2026-12-29).
		"one-account":      {Local: Answered(claude("only", 40, 60))},
		"no-signal":        {Local: Answered(claude("a", 3, 100), claude("b", 2, 100), claude("just-begun", 0, 167))},
		"no-accounts":      {Local: Answered()},
		"nothing-measured": {Local: Answered(nobody...), BoxesUnread: "HTTP 500"},
		"nothing-read":     {Local: Unread("timeout after 65s"), BoxesUnread: "timeout after 15s"},
	}
}

func render(t *testing.T, s Snapshot, p Page) string {
	t.Helper()
	var page strings.Builder
	if err := Render(&page, Derive(s, thursday0701), p); err != nil {
		t.Fatal(err)
	}
	return page.String()
}

var updatePages = flag.Bool("update-pages", false, "write the pages in testdata/ref anew")

// What `sr plot` shows. A page without numbers says why, and the command then ends as one that failed.
func TestThePagesAreAsRecorded(t *testing.T) {
	for name, snapshot := range pages() {
		file := "testdata/ref/" + name + ".txt"
		frame := Page{Cols: 100, Lines: 40}
		switch name {
		case "how-each-box-stands":
			frame = Page{} // a file or a pipe, of which nobody knows the size
		case "who-is-left-out":
			frame.Lines = 24
		}
		got := render(t, snapshot, frame)
		if *updatePages {
			if err := os.WriteFile(file, []byte(got), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if want, err := os.ReadFile(file); err != nil || got != string(want) {
			t.Errorf("%s (%v)\n--- want\n%s--- got\n%s", name, err, want, got)
		}
		if drawn := Derive(snapshot, thursday0701).Drawn(); drawn == strings.HasPrefix(name, "nothing-") {
			t.Errorf("%s: it counts as drawn: %v", name, drawn)
		}
	}
}

// The page fits a usual terminal of 80 columns.
func TestThePageFitsEightyColumns(t *testing.T) {
	for name, snapshot := range pages() {
		for line := range strings.Lines(render(t, snapshot, Page{Cols: 80, Lines: 40})) {
			if n := len([]rune(line)); n > 81 {
				t.Errorf("%s: %d wide: %q", name, n, line)
			}
		}
	}
}

// The owner, 2026-12-14: an account whose plan has no week is named, and that is no warning. One that a read failed to give is.
func TestAPlanWithNoWeekIsNotAWarning(t *testing.T) {
	page := render(t, pages()["who-is-left-out"], Page{Cols: 100, Lines: 40, Colour: true})
	for text, warns := range map[string]bool{"five-hour-only": false, "cut-new": true} {
		for line := range strings.Lines(page) {
			if strings.Contains(line, text) && strings.Contains(line, "\x1b["+sgrAmber+"m") != warns {
				t.Errorf("want %s as a warning: %v, and it stands so: %q", text, warns, line)
			}
		}
	}
}

// An account counts by its own week, wherever its provider puts that. A ChatGPT plan with five hours has its week in the second
// slot and one without in the first: accounts that changed plan were once named "no weekly window". A plan that is metered by
// the month has no week to wait for and is neither counted nor named (reported 2026-12-15), unless a read of it failed.
func TestAnAccountCountsByItsOwnWeek(t *testing.T) {
	month := Window{Name: "primary", LimitSeconds: 2592000, ResetAfterSeconds: 2592000}
	fiveHours := Window{Name: "primary", UsedPercent: 90, LimitSeconds: 18000, ResetAfterSeconds: 900}
	spark, sparkMonth := week("spark/primary", 30, 60), month
	spark.Feature, sparkMonth.Feature = "spark", "spark"
	dead := row("codex", "month-dead", month)
	dead.AuthValid = false
	m := Derive(Snapshot{Local: Answered(
		row("claude", "beside-a-models-week", Window{Name: "5h", UsedPercent: 90, LimitSeconds: 18000, ResetAfterSeconds: 900}, week("7d_fable", 80, 1), week("7d", 30, 60)),
		row("codex", "in-the-first-slot", week("primary", 2, 161)),
		row("codex", "in-the-second-slot", fiveHours, week("secondary", 78, 95)),
		row("codex", "month-only", month),
		row("codex", "month-and-a-models-week", month, spark),
		row("codex", "spend-seat", Window{Name: "spend", UsedPercent: 30, LimitSeconds: 2592000, ResetAfterSeconds: 200000}),
		row("codex", "a-models-month", sparkMonth), row("codex", "five-hours-only", fiveHours), row("codex", "no-windows"), dead, cut(row("codex", "month-cut", month)),
	)}, thursday0701)
	want := []Provider{
		{Name: "claude", Accounts: []Account{{ID: "beside-a-models-week", Used: 0.3, ElapsedHours: 108, ResetHours: 60, Size: 1}}},
		{Name: "codex", Accounts: []Account{{ID: "in-the-first-slot", Used: 0.02, ElapsedHours: 7, ResetHours: 161, Size: 1}, {ID: "in-the-second-slot", Used: 0.78, ElapsedHours: 73, ResetHours: 95, Size: 1}}},
	}
	if fmt.Sprint(m.Providers) != fmt.Sprint(want) {
		t.Errorf("counted %v\nwant %v", m.Providers, want)
	}
	var named []string
	for _, l := range m.LeftOut {
		named = append(named, l.ID)
	}
	if want := []string{"a-models-month", "five-hours-only", "month-cut", "month-dead", "no-windows"}; !slices.Equal(named, want) {
		t.Errorf("named as left out: %v, want %v", named, want)
	}
}

// An account whose week has just begun would divide by nothing.
func TestAWeekThatHasJustBegunHasNoCeilingYet(t *testing.T) {
	pool := Derive(Snapshot{Local: Answered(claude("fresh", 50, 168))}, thursday0701).Providers[0]
	if got, ok := pool.CeilingAt(0); ok {
		t.Errorf("at its start the ceiling is %v, want none", got)
	}
	if got, ok := pool.CeilingAt(1); !ok || got != 168 {
		t.Errorf("an hour on the ceiling is %v, %v; want 168", got, ok)
	}
}

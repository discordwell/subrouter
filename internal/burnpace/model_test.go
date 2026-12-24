package burnpace

import (
	"fmt"
	"slices"
	"testing"
)

func poolOf(rows ...Row) Provider {
	m := Derive(Snapshot{Local: Answered(rows...)}, thursday0701)
	if len(m.Providers) != 1 {
		panic(fmt.Sprintf("rows made %d pools", len(m.Providers)))
	}
	return m.Providers[0]
}

// An account whose week has just begun would divide by nothing.
func TestAWeekThatHasJustBegunHasNoCeilingYet(t *testing.T) {
	pool := poolOf(claude("fresh", 50, 168))
	if got, ok := pool.CeilingAt(0); ok {
		t.Errorf("at its start the ceiling is %v, want none", got)
	}
	if got, ok := pool.CeilingAt(1); !ok || got != 168 {
		t.Errorf("an hour on the ceiling is %v, %v; want 168", got, ok)
	}
}

// The page charts the pool with the most accounts that has a signal. What it
// says of expiring accounts leaves out one whose week has just begun.
func TestWhatIsChartedAndWhatExpires(t *testing.T) {
	small, large := []Row{claude("c", 50, 60)}, []Row{codex("x", 50, 60), codex("y", 50, 60)}
	for want, rows := range map[string][]Row{
		"codex":  append(large, small...),
		"claude": append(small, codex("x", 0, 60), codex("y", 0, 60)),
		"":       {claude("c", 0, 60)},
	} {
		if p, ok := Derive(Snapshot{Local: Answered(rows...)}, thursday0701).Charted(); p.Name != want || ok != (want != "") {
			t.Errorf("charted %q, %v; want %q", p.Name, ok, want)
		}
	}
	var ids []string
	for _, a := range Derive(Snapshot{Local: Answered(
		codex("x-one", 50, 60), claude("c-new", 50, 166), claude("c-one", 50, 40))}, thursday0701).Expiring() {
		ids = append(ids, a.ID)
	}
	if want := []string{"c-one", "x-one"}; !slices.Equal(ids, want) {
		t.Fatalf("expiring = %v, want %v", ids, want)
	}
}

// Claude reports a five-hour window and a week for one model beside the week of
// the account, which alone counts.
func TestWeekRulesAreTheOnlyWeek(t *testing.T) {
	row := claude("a", 30, 60)
	row.Windows = append([]Window{
		{Name: "5h", UsedPercent: 90, LimitSeconds: 18000, ResetAfterSeconds: 900},
		{Name: "7d_fable", UsedPercent: 80, LimitSeconds: 604800, ResetAfterSeconds: 3600}}, row.Windows...)
	if got, want := poolOf(row).Accounts, []Account{{ID: "a", Used: 0.3, ElapsedHours: 108, ResetHours: 60}}; !slices.Equal(got, want) {
		t.Fatalf("counted %v, want %v", got, want)
	}
}

// A ChatGPT plan with a 5 h window reports the 5 h as "primary" and the week
// as "secondary"; a plan without one reports the week as "primary". Four
// accounts that changed plan were once named "no weekly window" on every page
// though three of them had a week, in the other slot.
func TestACodexWeekIsCountedInEitherSlot(t *testing.T) {
	row := func(id string, windows ...Window) Row {
		return Row{Provider: "codex", ID: id, AuthMode: "oauth", AuthChecked: true, AuthValid: true, Windows: windows}
	}
	m := Derive(Snapshot{Local: Answered(
		row("week-in-primary", Window{Name: "primary", UsedPercent: 2, LimitSeconds: 604800, ResetAfterSeconds: 579600}),
		row("week-in-secondary",
			Window{Name: "primary", UsedPercent: 0, LimitSeconds: 18000, ResetAfterSeconds: 18000},
			Window{Name: "secondary", UsedPercent: 78, LimitSeconds: 604800, ResetAfterSeconds: 342000}),
		row("month-only", Window{Name: "primary", UsedPercent: 0, LimitSeconds: 2592000, ResetAfterSeconds: 2592000}),
	)}, thursday0701)

	want := []Provider{{Name: "codex", Accounts: []Account{
		{ID: "week-in-primary", Used: 0.02, ElapsedHours: 7, ResetHours: 161},
		{ID: "week-in-secondary", Used: 0.78, ElapsedHours: 73, ResetHours: 95},
	}}}
	if fmt.Sprint(m.Providers) != fmt.Sprint(want) {
		t.Fatalf("pools = %v, want %v", m.Providers, want)
	}
	if len(m.LeftOut) != 0 {
		t.Fatalf("left out = %v, want none: a plan metered by the month is not on the page", m.LeftOut)
	}
}

// A plan metered by a period longer than a week has no week to wait for, so
// its account is neither counted nor named. Reported 2026-12-15: a free-plan
// account, whose only window is 30 days, stood on every page as "no weekly
// window". A row a read failed to give is still named, whatever its plan, and
// so is a row with no week and no longer meter.
func TestAPlanMeteredByALongerPeriodIsNotOnThePage(t *testing.T) {
	month := Window{Name: "primary", LimitSeconds: 2592000, ResetAfterSeconds: 2592000}
	row := func(id string, windows ...Window) Row {
		return Row{Provider: "codex", ID: id, AuthMode: "oauth", AuthChecked: true, AuthValid: true, Windows: windows}
	}
	dead := row("month-dead", month)
	dead.AuthValid = false
	cut := row("month-cut", month)
	cut.SweepCut = true
	m := Derive(Snapshot{Local: Answered(
		row("month-only", month),
		row("spend-seat", Window{Name: "spend", UsedPercent: 30, LimitSeconds: 2592000, ResetAfterSeconds: 200000}),
		row("month-and-pool-week", month,
			Window{Name: "spark/primary", Feature: "spark", UsedPercent: 30, LimitSeconds: 604800, ResetAfterSeconds: 216000}),
		row("pool-month-only", Window{Name: "spark/primary", Feature: "spark", LimitSeconds: 2592000, ResetAfterSeconds: 2592000}),
		row("five-hour-only", Window{Name: "primary", UsedPercent: 5, LimitSeconds: 18000, ResetAfterSeconds: 900}),
		row("no-windows"),
		dead,
		cut,
		row("week", Window{Name: "primary", UsedPercent: 10, LimitSeconds: 604800, ResetAfterSeconds: 216000}),
	)}, thursday0701)

	wantLeft := []LeftOut{
		{Provider: "codex", ID: "five-hour-only", Why: LeftNoWeeklyWindow},
		{Provider: "codex", ID: "month-cut", Why: LeftUnmeasured},
		{Provider: "codex", ID: "month-dead", Why: LeftAuthInvalid},
		{Provider: "codex", ID: "no-windows", Why: LeftNoWeeklyWindow},
		{Provider: "codex", ID: "pool-month-only", Why: LeftNoWeeklyWindow},
	}
	if !slices.Equal(m.LeftOut, wantLeft) {
		t.Fatalf("left out = %v, want %v", m.LeftOut, wantLeft)
	}
	want := []Provider{{Name: "codex", Accounts: []Account{{ID: "week", Used: 0.1, ElapsedHours: 108, ResetHours: 60}}}}
	if fmt.Sprint(m.Providers) != fmt.Sprint(want) {
		t.Fatalf("pools = %v, want %v", m.Providers, want)
	}
}

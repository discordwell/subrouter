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

func TestCeilingWrapsNegativeElapsed(t *testing.T) {
	cases := []struct {
		name  string
		pool  Provider
		hours float64
		want  float64
		ok    bool
	}{
		{"a reset over a week out", poolOf(claude("far", 50, 178)), 0, 168.0 / 158, true},
		{"the same account 20 h on", poolOf(claude("far", 50, 178)), 20, 168.0 / 10, true},
		{"two windows, one rolling over", poolOf(claude("a", 50, 68), claude("b", 50, 108)), 100, 336.0 / 192, true},
		{"a window that has not run", poolOf(claude("fresh", 50, 168)), 0, 0, false},
		{"the same window an hour on", poolOf(claude("fresh", 50, 168)), 1, 168, true},
		{"no accounts", Provider{Name: "claude"}, 0, 0, false},
	}
	for _, c := range cases {
		got, ok := c.pool.CeilingAt(c.hours)
		if ok != c.ok || got != c.want {
			t.Errorf("%s: CeilingAt(%v) = %v, %v; want %v, %v", c.name, c.hours, got, ok, c.want, c.ok)
		}
	}
}

func TestPaceSignalChartedAndExpiring(t *testing.T) {
	pool := poolOf(claude("l-one", 50, 40), claude("l-two", 30, 100))
	if pace := fmt.Sprintf("%.4f", pool.Pace()); !pool.Signal() || pace != "0.6857" {
		t.Fatalf("signal %v, pace %s; want signal, pace 0.6857: 80%% drawn over 196 h of window", pool.Signal(), pace)
	}
	for name, p := range map[string]Provider{
		"under meter resolution": poolOf(claude("a", 2, 60), claude("b", 3, 60)),
		"under 5% of a week run": poolOf(claude("a", 90, 167.5)),
		"nothing drawn":          poolOf(claude("a", 0, 60)),
	} {
		if p.Signal() {
			t.Errorf("%s: signal, want none", name)
		}
	}

	charted := []struct {
		name string
		rows []Row
		want string
	}{
		{"most accounts", []Row{claude("c", 50, 60), codex("x", 50, 60), codex("y", 50, 60)}, "codex"},
		{"a tie", []Row{codex("x", 50, 60), claude("c", 50, 60)}, "claude"},
		{"the larger pool has no signal", []Row{claude("c", 50, 60), codex("x", 0, 60), codex("y", 0, 60)}, "claude"},
		{"no signal anywhere", []Row{claude("c", 0, 60)}, ""},
	}
	for _, c := range charted {
		p, ok := Derive(Snapshot{Local: Answered(c.rows...)}, thursday0701).Charted()
		if p.Name != c.want || ok != (c.want != "") {
			t.Errorf("%s: charted %q, %v; want %q", c.name, p.Name, ok, c.want)
		}
	}

	m := Derive(Snapshot{Local: Answered(
		codex("x-one", 50, 60), codex("x-two", 50, 60),
		claude("c-one", 50, 60), claude("c-new", 50, 166),
		claude("c-tie", 40, 60), claude("c-late", 40, 100),
	)}, thursday0701)
	var ids []string
	for _, a := range m.Expiring() {
		ids = append(ids, a.ID)
	}
	if want := []string{"c-one", "c-tie", "x-one"}; !slices.Equal(ids, want) {
		t.Fatalf("expiring = %v, want %v: claude first, ties in pool order, c-new too early, three at most", ids, want)
	}
}

func TestWeekRulesAreTheOnlyWeek(t *testing.T) {
	valid := func(provider, id string, windows ...Window) Row {
		return Row{Provider: provider, ID: id, AuthMode: "oauth", AuthChecked: true, AuthValid: true, Windows: windows}
	}
	m := Derive(Snapshot{Local: Answered(
		valid("codex", "five-hour-only", Window{Name: "primary", UsedPercent: 5, LimitSeconds: 18000, ResetAfterSeconds: 900}),
		valid("codex", "month-primary", Window{Name: "primary", UsedPercent: 0, LimitSeconds: 2592000, ResetAfterSeconds: 2592000}),
		valid("codex", "pool-week-only",
			Window{Name: "spark/primary", Feature: "spark", UsedPercent: 30, LimitSeconds: 604800, ResetAfterSeconds: 216000}),
		valid("codex", "spend", Window{Name: "spend", UsedPercent: 30, LimitSeconds: 2592000, ResetAfterSeconds: 200000}),
		valid("codex", "short-primary", Window{Name: "primary", UsedPercent: 30, LimitSeconds: 604799, ResetAfterSeconds: 200000}),
		valid("claude", "weekly", Window{Name: "weekly", UsedPercent: 30, LimitSeconds: 604800, ResetAfterSeconds: 200000}),
		valid("claude", "five-then-week",
			Window{Name: "5h", UsedPercent: 90, LimitSeconds: 18000, ResetAfterSeconds: 900},
			Window{Name: "7d", UsedPercent: 30, LimitSeconds: 604800, ResetAfterSeconds: 216000}),
		valid("claude", "no-limit", Window{Name: "7d", UsedPercent: 20, ResetAfterSeconds: 216000}),
		valid("codex", "week", Window{Name: "primary", UsedPercent: 10, LimitSeconds: 604800, ResetAfterSeconds: 216000}),
		valid("codex", "week-after-five-hour",
			Window{Name: "primary", UsedPercent: 5, LimitSeconds: 18000, ResetAfterSeconds: 900},
			Window{Name: "secondary", UsedPercent: 30, LimitSeconds: 604800, ResetAfterSeconds: 216000}),
		valid("codex", "week-after-pool",
			Window{Name: "spark/primary", Feature: "spark", UsedPercent: 90, LimitSeconds: 604800, ResetAfterSeconds: 3600},
			Window{Name: "primary", UsedPercent: 40, LimitSeconds: 604800, ResetAfterSeconds: 216000}),
		valid("kimi", "kimi", Window{Name: "7d", UsedPercent: 10, LimitSeconds: 604800, ResetAfterSeconds: 216000}),
	)}, thursday0701)

	wantLeft := []LeftOut{
		{Provider: "codex", ID: "five-hour-only", Why: LeftNoWeeklyWindow},
		{Provider: "codex", ID: "pool-week-only", Why: LeftNoWeeklyWindow},
		{Provider: "codex", ID: "short-primary", Why: LeftNoWeeklyWindow},
		{Provider: "claude", ID: "weekly", Why: LeftNoWeeklyWindow},
	}
	if !slices.Equal(m.LeftOut, wantLeft) {
		t.Fatalf("left out = %v, want %v", m.LeftOut, wantLeft)
	}
	wantPools := []Provider{
		{Name: "claude", Accounts: []Account{
			{ID: "five-then-week", Used: 0.3, ElapsedHours: 108, ResetHours: 60},
			{ID: "no-limit", Used: 0.2, ElapsedHours: 108, ResetHours: 60},
		}},
		{Name: "codex", Accounts: []Account{
			{ID: "week", Used: 0.1, ElapsedHours: 108, ResetHours: 60},
			{ID: "week-after-five-hour", Used: 0.3, ElapsedHours: 108, ResetHours: 60},
			{ID: "week-after-pool", Used: 0.4, ElapsedHours: 108, ResetHours: 60},
		}},
	}
	if fmt.Sprint(m.Providers) != fmt.Sprint(wantPools) {
		t.Fatalf("pools = %v, want %v", m.Providers, wantPools)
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

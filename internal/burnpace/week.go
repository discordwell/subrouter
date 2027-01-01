package burnpace

import (
	"cmp"
	"slices"
	"strings"
)

// weekRule says which of one provider's windows is the week.
type weekRule struct {
	provider string
	isWeek   func(Window) bool
	// isLongerMeter matches an account-wide window longer than a week. nil
	// when the provider has none.
	isLongerMeter func(Window) bool
	// hasNotBegun matches a week that is given no end before its first use. nil
	// when the provider always names one.
	hasNotBegun func(Window) bool
	// word is what the page calls the provider; "" is its own name.
	word string
}

// weekRules is the whole definition of the week. It also decides which
// providers can be in the numbers, which providers' left-out rows are named,
// and the order of the provider rows, so none of those can disagree with it.
//
// A codex week is the account-wide window of exactly 7 days, in either slot:
// a plan with a 5 h window reports the 5 h as "primary" and the week as
// "secondary", and a plan without one reports the week as "primary". The
// daemon's burn history reads the same week (usageMeterReadings).
//
// Never a week: a codex plan's account-wide window of another length (the
// free plan's 30 days), a usage-based codex seat's 30-day "spend" window, a
// codex model pool's own week, and claude's "5h", "extra" and model-scoped
// windows. A row with no week is named on the page, except one metered by a
// longer period (judgeRow).
var weekRules = []weekRule{
	{provider: "claude", isWeek: func(w Window) bool { return w.Name == "7d" }},
	{
		provider:      "codex",
		isWeek:        func(w Window) bool { return w.Feature == "" && w.LimitSeconds == weekSeconds },
		isLongerMeter: func(w Window) bool { return w.Feature == "" && w.LimitSeconds > weekSeconds },
	},
	{
		// The week for Google's own models. The one for Claude and GPT in its program is another limit.
		provider: "google", word: "gemini",
		isWeek:      func(w Window) bool { return w.Name == "gemini-weekly" },
		hasNotBegun: func(w Window) bool { return w.UsedPercent <= 0 && w.ResetAfterSeconds <= 0 },
	},
}

func weekRuleFor(provider string) (weekRule, bool) {
	for _, rule := range weekRules {
		if rule.provider == provider {
			return rule, true
		}
	}
	return weekRule{}, false
}

// weekOf returns the first of the row's windows, in its own order, that its
// provider's rule matches.
func weekOf(row Row) (Window, bool) {
	rule, ok := weekRuleFor(row.Provider)
	if !ok {
		return Window{}, false
	}
	for _, w := range row.Windows {
		if rule.isWeek(w) {
			return w, true
		}
	}
	return Window{}, false
}

// meteredByLongerPeriod reports whether the row's plan measures the account
// over a period longer than a week, as the free codex plan's 30 days. Such a
// row has no week to wait for.
func meteredByLongerPeriod(row Row) bool {
	rule, ok := weekRuleFor(row.Provider)
	return ok && rule.isLongerMeter != nil && slices.ContainsFunc(row.Windows, rule.isLongerMeter)
}

// rowKind is what one row adds to the page.
type rowKind uint8

const (
	// rowDropped is never counted and never named.
	rowDropped rowKind = iota
	// rowLeftOut is named on the page with a reason, and is not in the numbers.
	rowLeftOut
	// rowCounted enters the merge.
	rowCounted
)

type rowVerdict struct {
	kind    rowKind
	why     LeftOutReason
	account Account
	// stale is recorded even when the row then turns out to have rolled.
	stale bool
}

// judgeRow sorts one row of a scope whose reading is shift seconds old: 0 for
// a direct read, the body's age for a peer. A direct read's ResetAfterSeconds
// is taken as relative to now, so 0 reads as rolled.
func judgeRow(row Row, shift float64) rowVerdict {
	if row.ID == "" {
		return rowVerdict{kind: rowDropped}
	}
	week, ok := weekOf(row)
	if !ok || !row.AuthValid {
		switch {
		case !named(row):
			return rowVerdict{kind: rowDropped}
		case unmeasured(row):
			return rowVerdict{kind: rowLeftOut, why: LeftUnmeasured}
		case !row.AuthValid:
			return rowVerdict{kind: rowLeftOut, why: LeftAuthInvalid}
		case meteredByLongerPeriod(row):
			// 2026-12-15, the owner, of a free-plan account whose only
			// window is 30 days: "that one's fine. You can just remove that
			// from my list." Still named: a row with no week and no longer
			// meter, whose week a read should have given.
			return rowVerdict{kind: rowDropped}
		default:
			return rowVerdict{kind: rowLeftOut, why: LeftNoWeeklyWindow}
		}
	}
	rs := float64(week.ResetAfterSeconds) - shift
	if rule, _ := weekRuleFor(row.Provider); rule.hasNotBegun != nil && rule.hasNotBegun(week) {
		rs = weekSeconds
	}
	if rs <= 0 {
		return rowVerdict{kind: rowLeftOut, why: LeftRolled, stale: row.SweepCut}
	}
	return rowVerdict{
		kind:  rowCounted,
		stale: row.SweepCut,
		account: Account{
			ID:           row.ID,
			Label:        row.Label,
			Used:         week.UsedPercent / 100,
			ElapsedHours: (weekSeconds - rs) / 3600,
			ResetHours:   rs / 3600,
			Size:         cmp.Or(row.Size, 1),
		},
	}
}

// named reports whether a left-out row is named on the page. AuthMode gates
// only the naming: an API-key row with a valid week is counted.
func named(row Row) bool {
	_, ok := weekRuleFor(row.Provider)
	return ok && oauthOrUnset(row.AuthMode)
}

// unmeasured is the daemon's own "not measured this pass" rule.
func unmeasured(row Row) bool {
	if !oauthOrUnset(row.AuthMode) {
		return false
	}
	return row.SweepCut || !row.AuthChecked ||
		strings.Contains(row.Error, "context canceled") ||
		strings.Contains(row.Error, "context deadline exceeded")
}

func oauthOrUnset(mode string) bool { return mode == "" || mode == "oauth" }

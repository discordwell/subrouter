package main

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/mattn/go-runewidth"
)

// The Claude and Codex tables of `sr status`, bare `sr`, and the Claude
// pickers (PATCHES §113). The owner, 2026-11-28: "Can you just redesign this
// grid? A lot of the information is repeated." and "we do need a 5-hour
// occasionally just to show but the most important things are like 7 days, 7
// days of Fable. I guess showing what's active and burn down is fine. I'm
// just saying it. It feels just kind of janky and more words than
// necessary."
//
// So each fact is printed once: the week and the Fable week lead, as percent
// left; the weekly roll is its own column; a column that would say the same
// on every row goes away, and the plan they share moves to the group's
// title; one Status cell says what matters now. The other providers' tables
// keep their own columns (usageGridColumnsForRows).

// usagePlanLabels names a plan by what it is and what it costs a month, keyed
// by the lower-cased plan string a row carries. List prices as of 2026-11.
// The owner, 2026-11-28: "It should indicate when it says Pro: basically is
// it the $20 plan, the $100 plan, or the max plan? Can we do the same for
// Claude". The same day the owner confirmed the Claude prices and gave Codex
// Pro at $100, $200 and $500, which OpenAI's help page "About ChatGPT Pro
// tiers" names Pro 100, Pro 200 and Pro 500.
//
// Claude: "pro" is the credential's subscriptionType; "max 5x" and "max 20x"
// are "max" with the usage multiple its rateLimitTier names
// (CredentialInfo.PlanType). A server from before §113 publishes "max" alone,
// which says no price.
//
// Codex: the usage answer's plan_type, as `sr status` reads it (the token's
// chatgpt_plan_type is not consulted here). OpenAI documents no plan_type
// strings. "prolite", "pro" and "promax" for its Pro 100, Pro 200 and Pro 500
// tiers come from third-party reports (openai/codex issue 21216,
// steipete/CodexBar PR 5206, mstallone/runway PR 137) and one live reading of
// "pro" on an account billed $200; only "promax" was confirmed against a live
// answer there. A Pro tier's name carries its price, so it has no bracket.
//
// A plan missing here prints as its row carries it; "unknown" stays
// "unknown". `sr status --json` keeps the string the row carries
// (srStatusPlan), never this label.
var usagePlanLabels = map[accounts.Provider]map[string]string{
	accounts.ProviderClaude: {
		"pro":     "Pro ($20)",
		"max 5x":  "Max 5x ($100)",
		"max 20x": "Max 20x ($200)",
		"max":     "Max",
		"api key": "API key",
	},
	accounts.ProviderCodex: {
		"free":    "Free",
		"go":      "Go ($8)",
		"plus":    "Plus ($20)",
		"prolite": "Pro 100",
		"pro":     "Pro 200",
		"promax":  "Pro 500",
		"api key": "API key",
	},
}

// usagePlanLabel is the row's plan as the table names it.
func usagePlanLabel(row srUsageRow) string {
	return planLabel(usageProvider(row), usageGridPlan(row))
}

// planLabel is a provider's plan string as the table names it.
func planLabel(provider accounts.Provider, plan string) string {
	plan = strings.TrimSpace(plan)
	if label, ok := usagePlanLabels[provider][strings.ToLower(plan)]; ok {
		return label
	}
	return plan
}

// usesUsageTable reports a row the Claude or Codex table prints.
func usesUsageTable(row srUsageRow) bool {
	provider := usageProvider(row)
	return provider == accounts.ProviderClaude || provider == accounts.ProviderCodex
}

// usageTableColumn is one column of the Claude or Codex table: the cell it
// prints (a usageGridValues key), its title, the widest it grows, whether it
// is a percent column, and when a group shows it (nil: always).
//
// A percent column stands each cell's percent right-aligned under the title,
// and a cell's note (a meter's own roll time) after it.
type usageTableColumn struct {
	Key, Title string
	capWidth   int
	percent    bool
	shown      func(rows []srUsageRow, key string) bool
}

// claudeTableColumns and codexTableColumns are the two tables, in order.
var claudeTableColumns = []usageTableColumn{
	{Key: "Account", Title: "Account", capWidth: 48},
	{Key: "Plan", Title: "Plan", capWidth: 16, shown: usageTablePlansDiffer},
	{Key: "Week", Title: "Week", percent: true, shown: usageGridRowsHaveValue},
	{Key: "Fable", Title: "Fable", percent: true, shown: usageGridRowsHaveValue},
	{Key: "Opus", Title: "Opus", percent: true, shown: usageGridRowsHaveValue},
	{Key: "Sonnet", Title: "Sonnet", percent: true, shown: usageGridRowsHaveValue},
	// "we do need a 5-hour occasionally just to show" (the owner,
	// 2026-11-28): only a group that has a reading shows it.
	{Key: "Short", Title: "5h", percent: true, shown: usageGridRowsHaveValue},
	{Key: "Rolls", Title: "Rolls", shown: usageGridRowsHaveValue},
	{Key: "Reset", Title: "Resets", capWidth: 12, shown: usageGridRowsHaveValue},
	{Key: "Status", Title: "Status", capWidth: 30, shown: usageGridRowsHaveValue},
	{Key: "Spend", Title: "Spend", capWidth: 18, shown: claudeSpendOrderMatters},
	// "off · spend limit reached" is the widest cell Anthropic's known
	// reasons produce.
	{Key: "Extra", Title: "Extra usage", capWidth: 25, shown: claudeExtraUsageMatters},
	{Key: "ExtraAutoReload", Title: "Auto-reload", capWidth: 11, shown: usageGridRowsHaveValue},
	{Key: "Detail", Title: "Detail", capWidth: 28, shown: usageGridRowsHaveValue},
}

var codexTableColumns = []usageTableColumn{
	{Key: "Account", Title: "Account", capWidth: 48},
	{Key: "Plan", Title: "Plan", capWidth: 16, shown: usageTablePlansDiffer},
	{Key: "Week", Title: "Week", percent: true, shown: usageGridRowsHaveValue},
	{Key: "Short", Title: "5h", percent: true, shown: usageGridRowsHaveValue},
	{Key: "Rolls", Title: "Rolls", shown: usageGridRowsHaveValue},
	{Key: "Reset", Title: "Resets", capWidth: 12, shown: usageGridRowsHaveValue},
	{Key: "Status", Title: "Status", capWidth: 30, shown: usageGridRowsHaveValue},
}

// usageTableSharedPlan is the plan label every row that read its plan
// shares, and whether they share one. A row whose read failed says nothing
// about its plan, so it neither breaks the share nor sets it.
func usageTableSharedPlan(rows []srUsageRow) (string, bool) {
	plan, seen := "", false
	for _, row := range rows {
		if row.err != nil {
			continue
		}
		label := usagePlanLabel(row)
		if seen && label != plan {
			return "", false
		}
		plan, seen = label, true
	}
	return plan, true
}

func usageTablePlansDiffer(rows []srUsageRow, _ string) bool {
	_, shared := usageTableSharedPlan(rows)
	return !shared
}

// claudeSpendOrderMatters reports a group in which some account is not on
// its plan: an API key. A cost tier of "plan" on every row says nothing, so
// neither the Spend column nor the spend order in the title is printed then.
func claudeSpendOrderMatters(rows []srUsageRow, _ string) bool {
	for _, row := range rows {
		if usageProvider(row) == accounts.ProviderClaude && row.costTier != "" && row.costTier != "plan" {
			return true
		}
	}
	return false
}

// claudeExtraUsageMatters reports a group in which some account's paid extra
// usage is on or not known: "off" on every row says nothing.
func claudeExtraUsageMatters(rows []srUsageRow, _ string) bool {
	for _, row := range rows {
		text := usageGridClaudeExtraCell(row).Text
		if text != "" && text != "off" && !strings.HasPrefix(text, "off ·") {
			return true
		}
	}
	return false
}

// usageTableTitle is a group's title: "Claude · Max 20x ($200) · % left",
// with the plan only when every row shares it and it is known, "% left" only
// over a percent column, and the spend order only when the Spend column is
// printed.
func usageTableTitle(rows []srUsageRow) string {
	parts := []string{providerDisplayName(usageProvider(rows[0]))}
	if plan, shared := usageTableSharedPlan(rows); shared && plan != "" && !strings.EqualFold(plan, "unknown") {
		parts = append(parts, plan)
	}
	if slices.ContainsFunc([]string{"Week", "Fable", "Opus", "Sonnet", "Short"}, func(key string) bool { return usageGridRowsHaveValue(rows, key) }) {
		parts = append(parts, "% left")
	}
	if claudeSpendOrderMatters(rows, "") {
		parts = append(parts, "spend order: "+proxy.ClaudeCostOrder)
	}
	return strings.Join(parts, " · ")
}

// usageTableColumns lays out one Claude or Codex group: the columns it shows,
// each as wide as its widest cell up to its cap, fitted to the terminal.
func usageTableColumns(rows []srUsageRow, numbered bool, termWidth int) []usageGridColumn {
	spec := codexTableColumns
	if usageProvider(rows[0]) == accounts.ProviderClaude {
		spec = claudeTableColumns
	}
	columns := make([]usageGridColumn, 0, len(spec)+1)
	if numbered {
		columns = append(columns, usageGridColumn{Key: "#", Title: "#", Width: 3})
	}
	for _, column := range spec {
		if column.shown != nil && !column.shown(rows, column.Key) {
			continue
		}
		if !column.percent {
			columns = append(columns, usageGridColumn{Key: column.Key, Title: column.Title,
				Width: usageGridDesiredWidth(rows, column.Key, column.Title, column.capWidth)})
			continue
		}
		lead, notes := runewidth.StringWidth(column.Title), 0
		for _, row := range rows {
			cell := usageGridValues(row, "")[column.Key]
			lead = max(lead, runewidth.StringWidth(cell.Text))
			if cell.Note != "" {
				notes = max(notes, 1+runewidth.StringWidth(cell.Note))
			}
		}
		columns = append(columns, usageGridColumn{Key: column.Key, Title: column.Title, Width: lead + notes, Lead: lead})
	}
	return fitUsageTable(rows, columns, termWidth)
}

// fitUsageTable fits a Claude or Codex table to the terminal. The saved
// resets lose their date first, and the Opus and Sonnet meters go; then the
// wordy columns shrink to a floor that still reads; then more columns go, the
// saved resets before paid usage, as §46 has it; last the wordy columns
// shrink to their titles. Week, Fable, 5h and Rolls never shrink or go: they
// are what the owner reads first.
func fitUsageTable(rows []srUsageRow, columns []usageGridColumn, termWidth int) []usageGridColumn {
	over := func() bool { return termWidth > 0 && usageGridWidth(columns) > termWidth }
	if !over() {
		return columns
	}
	for i := range columns {
		if columns[i].Key == "Reset" {
			columns[i].Key = "ResetShort"
			columns[i].Width = usageGridDesiredWidth(rows, "ResetShort", columns[i].Title, 12)
		}
	}
	for _, key := range []string{"Sonnet", "Opus"} {
		if over() {
			columns = dropUsageGridColumn(columns, key)
		}
	}
	for _, floor := range []struct {
		key   string
		width int
	}{{"Account", 12}, {"Status", 12}, {"Plan", 10}, {"Detail", 12}, {"Spend", 10}, {"Extra", 8}} {
		for i := range columns {
			if columns[i].Key == floor.key && over() {
				columns[i].Width -= min(usageGridWidth(columns)-termWidth, max(0, columns[i].Width-floor.width))
			}
		}
	}
	for _, key := range []string{"ResetShort", "ExtraAutoReload", "Detail", "Spend", "Extra"} {
		if over() {
			columns = dropUsageGridColumn(columns, key)
		}
	}
	shrinkUsageGridColumnsToFit(columns, termWidth, []string{"Account", "Status", "Plan", "ResetShort"})
	return columns
}

// usageTableMeterCell is a percent column's cell: the meter's percent left,
// colored by how much is used, and in brackets its own roll time when it
// rolls more than an hour apart from the week, or when the row has no week
// ("0% (2h25m)"). A meter that rolls with the week leaves its time to Rolls.
func usageTableMeterCell(row srUsageRow, match func(accounts.UsageWindow) bool) usageGridCell {
	window, ok := firstUsageWindow(row.windows, match)
	if !ok {
		return usageGridCell{}
	}
	cell := usageGridCell{Text: compactPercentLeft(window.UsedPercent), Style: usageColor(window.UsedPercent)}
	if window.ResetAfterSeconds <= 0 {
		return cell
	}
	if week, ok := usageRowWeeklyWindow(row); ok && week.ResetAfterSeconds > 0 {
		apart := window.ResetAfterSeconds - week.ResetAfterSeconds
		if apart <= 3600 && apart >= -3600 {
			return cell
		}
	}
	cell.Note = "(" + compactDuration(window.ResetAfterSeconds) + ")"
	return cell
}

// usageTablePercentCell is a meter's percent left alone: the week, whose roll
// is Rolls, and the 5h, whose time Status gives when it is out.
func usageTablePercentCell(windows []accounts.UsageWindow, match func(accounts.UsageWindow) bool) usageGridCell {
	window, ok := firstUsageWindow(windows, match)
	if !ok {
		return usageGridCell{}
	}
	return usageGridCell{Text: compactPercentLeft(window.UsedPercent), Style: usageColor(window.UsedPercent)}
}

// usageTableRollsCell is the time to the weekly roll, once per row: "6d15h",
// or "stale" for a spent week whose reading is past its reset.
func usageTableRollsCell(row srUsageRow) usageGridCell {
	week, ok := usageRowWeeklyWindow(row)
	switch {
	case !ok:
		return usageGridCell{}
	case week.ResetAfterSeconds > 0:
		return usageGridCell{Text: compactDuration(week.ResetAfterSeconds)}
	case week.UsedPercent >= 100 && !week.ResetAt.IsZero():
		return usageGridCell{Text: "stale", Style: ansiDim}
	}
	return usageGridCell{}
}

func firstUsageWindow(windows []accounts.UsageWindow, match func(accounts.UsageWindow) bool) (accounts.UsageWindow, bool) {
	for _, window := range windows {
		if match(window) {
			return window, true
		}
	}
	return accounts.UsageWindow{}, false
}

// compactDuration is formatDuration without its spaces: "6d15h", "2h25m".
func compactDuration(seconds int64) string {
	return strings.ReplaceAll(formatDuration(seconds), " ", "")
}

// usageTableStatusCell is the Status cell (PATCHES §113): what matters now,
// in a few words. The first of these that holds:
//
//   - a local Codex record the serving daemon refuses: its spent meter if
//     one is spent (below), else "not serving" (PATCHES §136). The meter
//     says when the account is back, which a switch to it needs; the line
//     under sr status's table still says it does not serve. The pool will
//     not use it whatever else is true, and in the daemon's rows its error
//     is the refusal itself;
//   - a dead or unread login, in the words the State column used:
//     "revoked", "org disabled", "credit spent, probe in 3h" (an API key
//     whose credit is spent), "usage throttled", "error";
//   - a spent meter: "week out" (Codex: "limit reached", "spend cap
//     reached"), "5h out, back 2h25m", "Fable out";
//   - the router draining the account: "draining 0/2", sessions in flight
//     of its allowance;
//   - its holder's choice, published in real mode, to run it to its limit
//     for its next saved reset: "chosen Fable #1", "chosen week #2";
//   - "active";
//   - the router refusing the account a new session, in its verdict's words
//     ("below reserve", "at cap 2/2"). A row with no verdict -- one this
//     process read itself while no daemon answered, or one from a server
//     before §31 -- says what the CLI's own check says, "not routable",
//     which is not the router's gate (ops/skills/subrouter/SKILL.md).
func usageTableStatusCell(row srUsageRow) usageGridCell {
	if row.servingRefusal != "" {
		if cell, spent := spentMeterStatusCell(row); spent {
			return cell
		}
		return usageGridCell{Text: "not serving", Style: ansiRed}
	}
	if !row.revokedSince.IsZero() {
		return usageGridCell{Text: revokedLabel(row), Style: ansiRed}
	}
	if claudeCreditCooldownActive(row) {
		return usageGridCell{Text: "credit spent, probe in " + compactDuration(int64(time.Until(row.creditsExhaustedUntil).Seconds())), Style: ansiYellow}
	}
	throttled := row.usageThrottled || (row.err != nil && serverUsageThrottleError(row.err.Error()))
	switch {
	case throttled && !hasAccountWideQuotaEvidence(row.windows):
		// A telemetry 429 proves nothing about quota (compactPickReason);
		// with an account-wide reading the meters below speak instead.
		return usageGridCell{Text: "usage throttled", Style: ansiYellow}
	case !throttled && (row.err != nil || (row.authChecked && !row.authValid)):
		return usageGridCell{Text: "error", Style: ansiRed}
	}
	if cell, spent := spentMeterStatusCell(row); spent {
		return cell
	}
	verdict := row.verdict
	if verdict != nil && verdict.Reason == selectacct.VerdictBurndown {
		return usageGridCell{Text: "draining" + verdictSessions(verdict), Style: ansiGreen}
	}
	if choice := row.resetChoice; choice != nil {
		return usageGridCell{Text: fmt.Sprintf("chosen %s #%d", resetChoiceMeterWord(choice.Meter), choice.Order), Style: ansiGreen}
	}
	if usageRowActive(row) {
		return usageGridCell{Text: "active", Style: ansiCyan}
	}
	if verdict != nil {
		if verdict.Eligible {
			return usageGridCell{}
		}
		return usageGridCell{Text: verdictRefusalWords(verdict), Style: ansiYellow}
	}
	if row.authMode == accounts.AuthModeOAuth && len(row.windows) > 0 && !usableForNewSession(row.score) {
		return usageGridCell{Text: "not routable"}
	}
	return usageGridCell{}
}

// spentMeterStatusCell is the Status cell's spent-meter words, when a meter
// of row is spent: "week out" (Codex: "limit reached", "spend cap
// reached"), "5h out, back 2h25m", "Fable out".
func spentMeterStatusCell(row srUsageRow) (usageGridCell, bool) {
	if window, cooked := accounts.WeeklyCookedWindow(slices.DeleteFunc(slices.Clone(row.windows), isClaudeModelMeterWindow)); cooked {
		text := "week out"
		switch {
		case window.Name == "reached":
			text = "limit reached"
		case accounts.IsSpendWindow(window):
			text = "spend cap reached"
		}
		return usageGridCell{Text: text, Style: ansiRed}, true
	}
	for _, window := range row.windows {
		if accountWideWindow(isShortQuotaWindow)(window) && clampUsagePercent(window.UsedPercent) >= 100 {
			text := "5h out"
			if window.ResetAfterSeconds > 0 {
				text += ", back " + compactDuration(window.ResetAfterSeconds)
			}
			return usageGridCell{Text: text, Style: ansiYellow}, true
		}
	}
	if spent := spentClaudeModelMeters(row); len(spent) > 0 {
		return usageGridCell{Text: strings.Join(spent, "/") + " out", Style: ansiYellow}, true
	}
	return usageGridCell{}, false
}

// spentClaudeModelMeters names each per-model meter of a Claude row that is
// spent, once, as its column names it: Fable, Opus and Sonnet by the windows
// their cells read, any other model pool by its feature.
func spentClaudeModelMeters(row srUsageRow) []string {
	if usageProvider(row) != accounts.ProviderClaude {
		return nil
	}
	var out []string
	for _, window := range row.windows {
		if clampUsagePercent(window.UsedPercent) < 100 {
			continue
		}
		label := ""
		switch {
		case isClaudeOAuthAppsWeeklyWindow(window):
			label = "Fable"
		case isClaudeOpusWeeklyWindow(window):
			label = "Opus"
		case isClaudeSonnetWeeklyWindow(window):
			label = "Sonnet"
		case isModelScopedWindow(window):
			label = modelScopedWindowLabel(window)
		}
		if label != "" && !slices.Contains(out, label) {
			out = append(out, label)
		}
	}
	return out
}

// isClaudeModelMeterWindow is a window the Fable, Opus or Sonnet column
// prints, matched by name as those cells match it: never the week, though an
// older reading may carry it with no feature.
func isClaudeModelMeterWindow(window accounts.UsageWindow) bool {
	return isClaudeOAuthAppsWeeklyWindow(window) || isClaudeOpusWeeklyWindow(window) || isClaudeSonnetWeeklyWindow(window)
}

// usageRowActive is the account the pool or this machine marks active; for
// an API key, one with a session on it, as the State column had it.
func usageRowActive(row srUsageRow) bool {
	if row.authMode == accounts.AuthModeAPIKey {
		return row.active || (row.sessionsKnown && row.assignedSessions > 0)
	}
	return row.active
}

// verdictSessions is " 1/2", a verdict's sessions in flight of its allowance,
// or "" when it has no allowance.
func verdictSessions(verdict *selectacct.NewSessionVerdict) string {
	if verdict.AllowedSessions <= 0 {
		return ""
	}
	return fmt.Sprintf(" %d/%d", verdict.LiveSessions, verdict.AllowedSessions)
}

// verdictReasonWords is each refusal reason of a verdict
// (selectacct.Verdict*, and the ones only the proxy knows) in the words
// Status prints. A reason not listed prints with spaces for underscores.
var verdictReasonWords = map[string]string{
	selectacct.VerdictExhausted:      "exhausted",
	selectacct.VerdictHoldout:        "holdout",
	selectacct.VerdictAtCap:          "at cap",
	selectacct.VerdictShortFloor:     "5h low",
	selectacct.VerdictBelowReserve:   "below reserve",
	selectacct.VerdictBurnProjection: "5h burn high",
	selectacct.VerdictQueueClosed:    "queue closed",
	selectacct.VerdictPinOnly:        "pin only",
	"auth_invalid":                   "login invalid",
	"not_oauth":                      "not OAuth",
}

func verdictRefusalWords(verdict *selectacct.NewSessionVerdict) string {
	words, ok := verdictReasonWords[verdict.Reason]
	if !ok {
		words = strings.ReplaceAll(verdict.Reason, "_", " ")
	}
	if verdict.Reason == selectacct.VerdictAtCap {
		words += verdictSessions(verdict)
	}
	return words
}

func resetChoiceMeterWord(meter selectacct.ResetChoiceMeter) string {
	switch meter {
	case selectacct.ResetChoiceFable:
		return "Fable"
	case selectacct.ResetChoiceWeek, selectacct.ResetChoiceCodexWeek:
		return "week"
	}
	return string(meter)
}

// usageTableSpendCell is the server's Claude cost tier: "1 plan", "2 api
// credits". A key whose credit is spent says so in Status.
func usageTableSpendCell(row srUsageRow) usageGridCell {
	if row.costTier == "" {
		return usageGridCell{}
	}
	text := strings.ReplaceAll(row.costTier, "-", " ")
	if row.costTierRank > 0 {
		text = fmt.Sprintf("%d %s", row.costTierRank, text)
	} else if row.credit != nil && row.credit.Promoted {
		text = "0 " + text + " (deadline)"
	}
	return usageGridCell{Text: text, Style: ansiDim}
}

// usageTableVerdict reads a status row's router verdict and its holder's
// reset choice (published in real mode only) off its normalized view.
// Absent is no verdict, never "ineligible", and a choice this build does
// not rank on is none.
func usageTableVerdict(normalized *proxy.NormalizedUsage) (*selectacct.NewSessionVerdict, *selectacct.ResetChoice) {
	if normalized == nil {
		return nil, nil
	}
	choice := normalized.ResetChoice
	if choice != nil && !choice.Known() {
		choice = nil
	}
	return normalized.NewSession, choice
}

package main

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/models"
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

// usesUsageTable reports a row that the table of Claude, Codex or Gemini prints.
func usesUsageTable(row srUsageRow) bool {
	provider := usageProvider(row)
	return provider == accounts.ProviderClaude || provider == accounts.ProviderCodex || provider == proxy.ProviderGoogle
}

// usageTableColumn is one column of the Claude or Codex table: the cell it
// prints (a key of usageGridCellOf), its title, the widest it grows, whether it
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

// claudeTableColumns and codexTableColumns are the two tables, in order. Between
// Claude's week and its 5h stands a column for each limit that a family of models
// has for itself.
var claudeTableColumns = []usageTableColumn{
	{Key: "Account", Title: "Account", capWidth: 48},
	{Key: "Plan", Title: "Plan", capWidth: 16, shown: usageTablePlansDiffer},
	{Key: "Week", Title: "Week", percent: true, shown: usageGridRowsHaveValue},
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

// geminiTableColumns is the table of the accounts of Google's own program. Its five hours have their own time beside them, since nobody
// but a look at the page says when they are full again.
var geminiTableColumns = []usageTableColumn{
	{Key: "Account", Title: "Account", capWidth: 48},
	{Key: "Week", Title: "Week", percent: true, shown: usageGridRowsHaveValue},
	{Key: "ShortBack", Title: "5h", percent: true, shown: usageGridRowsHaveValue},
	{Key: "Rolls", Title: "Rolls", shown: usageGridRowsHaveValue},
	{Key: "Chats", Title: "Chats", shown: usageGridRowsHaveValue},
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
	if usageProvider(rows[0]) == proxy.ProviderGoogle {
		parts[0] = "Gemini" // the owner, 2027-01-01: "include Gemini accounts"
	}
	if plan, shared := usageTableSharedPlan(rows); shared && plan != "" && !strings.EqualFold(plan, "unknown") {
		parts = append(parts, plan)
	}
	if slices.ContainsFunc(usageTableSpec(rows), func(column usageTableColumn) bool { return column.percent && column.shown(rows, column.Key) }) {
		parts = append(parts, "% left")
	}
	if claudeSpendOrderMatters(rows, "") {
		parts = append(parts, "spend order: "+proxy.ClaudeCostOrder)
	}
	return strings.Join(parts, " · ")
}

func usageTableSpec(rows []srUsageRow) []usageTableColumn {
	switch usageProvider(rows[0]) {
	case accounts.ProviderCodex:
		return codexTableColumns
	case proxy.ProviderGoogle:
		return geminiTableColumns
	}
	for _, row := range rows {
		for _, window := range row.windows {
			limitOf(window) // one may be of a family that nobody knew
		}
	}
	var limits []usageTableColumn
	for _, family := range models.Families() {
		limits = append(limits, usageTableColumn{Key: family.Title, Title: family.Title, percent: true, shown: usageGridRowsHaveValue})
	}
	week := slices.IndexFunc(claudeTableColumns, func(column usageTableColumn) bool { return column.Key == "Week" })
	return slices.Insert(slices.Clone(claudeTableColumns), week+1, limits...)
}

// usageTableColumns lays out one Claude or Codex group: the columns it shows,
// each as wide as its widest cell up to its cap, fitted to the terminal.
func usageTableColumns(rows []srUsageRow, numbered bool, termWidth int) []usageGridColumn {
	spec := usageTableSpec(rows)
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
			cell := usageGridCellOf(row, column.Key)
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
// resets lose their date first, and the limits go that not every account has for
// a model; then the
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
	for _, family := range slices.Backward(models.Families()) {
		if over() && !family.OwnLimit {
			columns = dropUsageGridColumn(columns, family.Title)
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

// meterCell is a percent column's cell: the meter's percent left,
// colored by how much is used, and in brackets its own roll time when it
// rolls more than an hour apart from the week, or when the row has no week
// ("0% (2h25m)"). A meter that rolls with the week leaves its time to Rolls.
func meterCell(row srUsageRow, match func(accounts.UsageWindow) bool) usageGridCell {
	cell := percentCell(match)(row)
	window, _ := firstUsageWindow(row.windows, match)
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

// percentCell is a meter's percent left alone: the week, whose roll
// is Rolls, and the 5h, whose time Status gives when it is out.
func percentCell(match func(accounts.UsageWindow) bool) func(srUsageRow) usageGridCell {
	return func(row srUsageRow) usageGridCell {
		window, ok := firstUsageWindow(row.windows, match)
		if !ok {
			return usageGridCell{}
		}
		return usageGridCell{Text: compactPercentLeft(window.UsedPercent), Style: usageColor(window.UsedPercent)}
	}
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

// usageRowStatus is what matters now about a Claude or Codex account, for the
// table and for the JSON alike: the Status cell in a few words (PATCHES §113),
// and the state that `sr status --json` names. The first of these that holds:
//
//   - a Codex record that its daemon refuses to serve: "not serving". The
//     line under the table says why;
//   - a dead or unread login: "revoked", "org disabled", "credit spent, probe
//     in 3h" (an API key whose credit is spent), "usage throttled", "error";
//   - a spent meter: "week out" (Codex: "limit reached", "spend cap
//     reached"), "5h out, back 2h25m", "Fable out", and "on credits" or "on extra usage" for one
//     that goes on with its credits. An account whose Fable
//     meter alone is spent still works, so its state is the one below;
//   - the router draining the account: "draining 0/2", sessions in flight
//     of its allowance;
//   - "active";
//   - the router refusing the account a new session, in its verdict's words
//     ("below reserve", "at cap 2/2"). A row with no verdict says nothing.
//
// An account chosen for its saved reset prints nothing here. Owner,
// 2026-12-21: turn it off, it confused more than it told (PATCHES §139).
func usageRowStatus(row srUsageRow) (state string, cell usageGridCell) {
	throttled := row.usageThrottled || (row.err != nil && serverUsageThrottleError(row.err.Error()))
	spentState, spent := spentMeterStatus(row)
	if usageProvider(row) == proxy.ProviderGoogle {
		if row.err != nil {
			return srStatusStateError, usageGridCell{Text: row.quotaStatus, Style: ansiRed}
		}
		return cmp.Or(spentState, srStatusStateReady), withAge(row, spent)
	}
	switch {
	case row.servingRefusal != "":
		return srStatusStateError, usageGridCell{Text: "not serving", Style: ansiRed}
	case !row.revokedSince.IsZero():
		return srStatusStateError, usageGridCell{Text: revokedLabel(row), Style: ansiRed}
	case claudeCreditCooldownActive(row):
		return srStatusStateTemp, usageGridCell{Text: "credit spent, probe in " + compactDuration(int64(time.Until(row.creditsExhaustedUntil).Seconds())), Style: ansiYellow}
	case throttled && !hasAccountWideQuotaEvidence(row.windows):
		// A telemetry 429 proves nothing about quota (compactPickReason);
		// with an account-wide reading the meters below speak instead.
		return srStatusStateThrottled, usageGridCell{Text: "usage throttled", Style: ansiYellow}
	case !throttled && (row.err != nil || (row.authChecked && !row.authValid)):
		return srStatusStateError, usageGridCell{Text: "error", Style: ansiRed}
	case spentState != "" && row.verdict != nil && row.verdict.Reason == selectacct.VerdictOnCredits:
		return spentState, usageGridCell{Text: "on credits", Style: ansiYellow}
	case spentState != "" && row.verdict != nil && row.verdict.Reason == selectacct.VerdictOnExtraUsage:
		return spentState, usageGridCell{Text: "on extra usage", Style: ansiYellow}
	case spentState != "":
		return spentState, spent
	}
	verdict := row.verdict
	switch {
	case usageRowActive(row):
		state, cell = srStatusStateActive, usageGridCell{Text: "active", Style: ansiCyan}
	case verdict != nil && !verdict.Eligible:
		state, cell = srStatusStateProtected, usageGridCell{Text: verdictRefusalWords(verdict), Style: ansiYellow}
	case row.gtoRecommended:
		state = srStatusStateRec
	default:
		state = srStatusStateReady
	}
	if row.first != nil && verdict != nil && verdict.Eligible {
		cell = usageGridCell{Text: "first" + verdictSessions(verdict), Style: ansiGreen}
	}
	if spent := spentClaudeModelMeters(row); len(spent) > 0 {
		cell = usageGridCell{Text: strings.Join(spent, "/") + " out", Style: ansiYellow}
	}
	return state, cell
}

// spentMeterStatus is the state and the cell of an account with a spent meter
// that every model needs, "" without one.
func spentMeterStatus(row srUsageRow) (string, usageGridCell) {
	if window, cooked := accounts.WeeklyCookedWindow(slices.DeleteFunc(slices.Clone(row.windows), isClaudeModelMeterWindow)); cooked {
		text := "week out"
		switch {
		case window.Name == "reached":
			text = "limit reached"
		case accounts.IsSpendWindow(window):
			text = "spend cap reached"
		}
		return srStatusStateCooked, usageGridCell{Text: text, Style: ansiRed}
	}
	for _, window := range row.windows {
		if accountWideWindow(isShortQuotaWindow)(window) && clampUsagePercent(window.UsedPercent) >= 100 {
			text := "5h out"
			if window.ResetAfterSeconds > 0 {
				text += ", back " + compactDuration(window.ResetAfterSeconds)
			}
			return srStatusStateTemp, usageGridCell{Text: text, Style: ansiYellow}
		}
	}
	return "", usageGridCell{}
}

// spentClaudeModelMeters names each per-model meter of a Claude row that is
// spent, once, as its column names it.
func spentClaudeModelMeters(row srUsageRow) []string {
	if usageProvider(row) != accounts.ProviderClaude {
		return nil
	}
	var out []string
	for _, window := range row.windows {
		if clampUsagePercent(window.UsedPercent) < 100 {
			continue
		}
		label := window.Feature
		if family, ok := limitOf(window); ok {
			label = family.Title
		}
		if label != "" && !slices.Contains(out, label) {
			out = append(out, label)
		}
	}
	return out
}

// isClaudeModelMeterWindow is a window that a model's own column prints: never the
// week, though an older reading may carry it with no feature.
func isClaudeModelMeterWindow(window accounts.UsageWindow) bool {
	_, ok := limitOf(window)
	return ok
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

// usageTableSpendCell is the server's Claude cost tier: "1 plan", "2 api
// credits". A key whose credit is spent says so in Status.
func usageTableSpendCell(row srUsageRow) usageGridCell {
	if row.costTier == "" {
		return usageGridCell{}
	}
	text := strings.ReplaceAll(row.costTier, "-", " ")
	if row.costTierRank > 0 {
		text = fmt.Sprintf("%d %s", row.costTierRank, text)
	}
	return usageGridCell{Text: text, Style: ansiDim}
}

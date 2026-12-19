package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// PATCHES §113: the Claude and Codex tables print each fact once, lead with
// the week and the Fable week, put a plan every row shares in the title, and
// say what matters now in one Status cell.

// tableClaudeRow is a Claude account as a server's row carries it: its plan,
// its week and Fable meters rolling together, paid usage off, its plan's cost
// tier, and a verdict that takes new sessions.
func tableClaudeRow(id, plan string, weekUsed, fableUsed float64, roll time.Duration) srUsageRow {
	seconds := int64(roll / time.Second)
	windows := []accounts.UsageWindow{
		{Name: "7d", UsedPercent: weekUsed, LimitWindowSeconds: 7 * 86400, ResetAfterSeconds: seconds},
		{Name: "oauth-apps-weekly", Feature: "claude-fable", UsedPercent: fableUsed, LimitWindowSeconds: 7 * 86400, ResetAfterSeconds: seconds},
	}
	return srUsageRow{
		email: id, provider: accounts.ProviderClaude, authMode: accounts.AuthModeOAuth, planType: plan,
		authChecked: true, authValid: true, windows: windows, score: scoreFromWindows(id, windows),
		costTier: "plan", costTierRank: 1, extraUsage: &accounts.ExtraUsageInfo{},
		verdict: &selectacct.NewSessionVerdict{Eligible: true, Reason: selectacct.VerdictEligible},
	}
}

// tableCodexRow is a Codex login with its week and no reset credit left.
func tableCodexRow(email, plan string, weekUsed float64, roll time.Duration) srUsageRow {
	windows := []accounts.UsageWindow{
		{Name: "secondary", UsedPercent: weekUsed, LimitWindowSeconds: 7 * 86400, ResetAfterSeconds: int64(roll / time.Second)},
	}
	return srUsageRow{
		email: email, provider: accounts.ProviderCodex, authMode: accounts.AuthModeOAuth, planType: plan,
		windows: windows, score: scoreFromWindows(email, windows),
		complimentaryReset: &accounts.ComplimentaryResetInfo{Known: true, Remaining: new(int)},
	}
}

func renderUsageTable(t *testing.T, width string, rows []srUsageRow) string {
	t.Helper()
	t.Setenv("COLUMNS", width)
	t.Setenv("NO_COLOR", "1")
	var out bytes.Buffer
	displayUsageRows(&out, "sr", rows, false)
	return out.String()
}

// usageTableBlock is the group of text whose title starts with title, up to
// the blank line after it, each line without its trailing padding.
func usageTableBlock(t *testing.T, text, title string) string {
	t.Helper()
	var block []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, " ")
		if len(block) == 0 && !strings.HasPrefix(line, title) {
			continue
		}
		if line == "" {
			break
		}
		block = append(block, line)
	}
	if len(block) == 0 {
		t.Fatalf("no group titled %q in:\n%s", title, text)
	}
	return strings.Join(block, "\n") + "\n"
}

func assertUsageTable(t *testing.T, where, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s:\n--- want\n%s--- got\n%s", where, want, got)
	}
}

// The six accounts of the owner's 2026-11-28 table (renamed), as a server
// publishes them, through `sr status`: each meter's percent once, the roll
// once, Fable's own time only where it rolls apart from the week (delta), a
// 5h column because one row read its 5h, no Tier or Extra usage column
// because every row is on its plan with paid usage off, no "used" in Resets,
// and the router's draining verdict in Status.
func TestStatusTableClaudeGroupSaysEachFactOnce(t *testing.T) {
	for _, tc := range []struct{ width, want string }{
		{"120", `Claude · Max 20x ($200) · % left
Account              Week  Fable          5h  Rolls  Resets       Status
───────────────────  ────  ─────────────  ──  ─────  ───────────  ──────────────────
alpha                100%   100%              6d15h
bravo                 48%     0%              5d13h               Fable out
charlie@example.com  100%   100%              4d15h               active
delta                  1%     0% (2h25m)  0%  3d2h   1 Fable 3/9  5h out, back 2h25m
echo                   0%    58%              3d     1 Fable 3/9  week out
foxtrot                7%    80%              1d1h   1 Fable 3/9  draining 0/2
`},
		// 80 columns: the saved resets lose their date.
		{"80", `Claude · Max 20x ($200) · % left
Account              Week  Fable          5h  Rolls  Resets   Status
───────────────────  ────  ─────────────  ──  ─────  ───────  ──────────────────
alpha                100%   100%              6d15h
bravo                 48%     0%              5d13h           Fable out
charlie@example.com  100%   100%              4d15h           active
delta                  1%     0% (2h25m)  0%  3d2h   1 Fable  5h out, back 2h25m
echo                   0%    58%              3d     1 Fable  week out
foxtrot                7%    80%              1d1h   1 Fable  draining 0/2
`},
	} {
		t.Run(tc.width, func(t *testing.T) {
			t.Setenv("COLUMNS", tc.width)
			got, err := runSRStatusAgainstFixture(t, []string{"status"}, "testdata/sr_status_grid_usage_status.json")
			if err != nil {
				t.Fatal(err)
			}
			assertUsageTable(t, "COLUMNS="+tc.width, usageTableBlock(t, got, "Claude · "), tc.want)
			assertUsageGridLineWidths(t, got, mustAtoi(t, tc.width))
		})
	}
}

// Plans that differ get a Plan column, each named with its price, and the
// title names none. One plan for every row goes in the title.
func TestStatusTableNamesThePlanOnceOrPerRow(t *testing.T) {
	day := 24 * time.Hour
	rows := []srUsageRow{
		tableClaudeRow("alpha", "max 20x", 10, 0, 6*day+time.Hour),
		tableClaudeRow("bravo", "max 5x", 30, 20, 2*day+3*time.Hour),
		tableClaudeRow("charlie", "pro", 90, 50, 20*time.Hour),
	}
	assertUsageTable(t, "mixed", usageTableBlock(t, renderUsageTable(t, "120", rows), "Claude · "), `Claude · % left
Account  Plan            Week  Fable  Rolls  Resets
───────  ──────────────  ────  ─────  ─────  ──────
alpha    Max 20x ($200)   90%   100%  6d1h   ?
bravo    Max 5x ($100)    70%    80%  2d3h   ?
charlie  Pro ($20)        10%    50%  20h    ?
`)
	for i := range rows {
		rows[i].planType = "max 5x"
	}
	// A row whose read failed says nothing about its plan.
	failed := tableClaudeRow("delta", "unknown", 0, 0, day)
	failed.err = errors.New("Claude OAuth refresh failed")
	rows = append(rows, failed)
	got := renderUsageTable(t, "120", rows)
	if block := usageTableBlock(t, got, "Claude · "); !strings.HasPrefix(block, "Claude · Max 5x ($100) · % left\nAccount  Week") {
		t.Fatalf("one plan for every row read belongs in the title:\n%s", block)
	}
}

// The cost tier and the spend order say something only when an account is
// not on its plan; paid usage only when an account has it on.
func TestStatusTableShowsSpendAndPaidUsageOnlyWhenTheyDiffer(t *testing.T) {
	day := 24 * time.Hour
	plans := []srUsageRow{
		tableClaudeRow("alpha", "max 20x", 10, 0, 6*day+time.Hour),
		tableClaudeRow("bravo", "max 20x", 30, 20, 2*day+3*time.Hour),
	}
	got := renderUsageTable(t, "120", plans)
	for _, unwanted := range []string{"Spend", "spend order", "1 plan", "Extra usage", "off"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("every row on its plan, paid usage off, yet the table prints %q:\n%s", unwanted, got)
		}
	}

	key := srUsageRow{email: "key-one", provider: accounts.ProviderClaude, authMode: accounts.AuthModeAPIKey, planType: "api key",
		costTier: "api-credits", costTierRank: 2, creditsExhaustedUntil: time.Now().Add(3*time.Hour + 5*time.Minute + 30*time.Second)}
	assertUsageTable(t, "an API key", usageTableBlock(t, renderUsageTable(t, "160", append(plans[:2:2], key)), "Claude · "),
		`Claude · % left · spend order: plan > API credits > 503 (paid extra usage is never used)
Account  Plan            Week  Fable  Rolls  Resets  Status                       Spend
───────  ──────────────  ────  ─────  ─────  ──────  ───────────────────────────  ─────────────
alpha    Max 20x ($200)   90%   100%  6d1h   ?                                    1 plan
bravo    Max 20x ($200)   70%    80%  2d3h   ?                                    1 plan
key-one  API key                                     credit spent, probe in 3h5m  2 api credits
`)

	on := plans[0]
	on.extraUsage = &accounts.ExtraUsageInfo{IsEnabled: true, MonthlyLimit: srFloatPtr(5000), UsedCredits: srFloatPtr(1250)}
	assertUsageTable(t, "paid usage on", usageTableBlock(t, renderUsageTable(t, "120", []srUsageRow{on, plans[1]}), "Claude · "),
		`Claude · Max 20x ($200) · % left
Account  Week  Fable  Rolls  Resets  Extra usage
───────  ────  ─────  ─────  ──────  ─────────────
alpha     90%   100%  6d1h   ?       $12.50/$50.00
bravo     70%    80%  2d3h   ?       off
`)
}

// "we do need a 5-hour occasionally just to show" (the owner, 2026-11-28):
// no 5h reading, no 5h column; one row's reading brings it back.
func TestStatusTableShowsThe5hOnlyWhenARowReadIt(t *testing.T) {
	day := 24 * time.Hour
	rows := []srUsageRow{
		tableClaudeRow("alpha", "max 20x", 10, 0, 6*day+time.Hour),
		tableClaudeRow("bravo", "max 20x", 30, 20, 2*day+3*time.Hour),
	}
	if got := renderUsageTable(t, "120", rows); strings.Contains(got, "5h") {
		t.Fatalf("no row read its 5h, yet:\n%s", got)
	}
	rows[1].windows = append(rows[1].windows, accounts.UsageWindow{Name: "5h", UsedPercent: 35, LimitWindowSeconds: 5 * 3600, ResetAfterSeconds: 3600})
	assertUsageTable(t, "one 5h reading", usageTableBlock(t, renderUsageTable(t, "120", rows), "Claude · "), `Claude · Max 20x ($200) · % left
Account  Week  Fable   5h  Rolls  Resets
───────  ────  ─────  ───  ─────  ──────
alpha     90%   100%       6d1h   ?
bravo     70%    80%  65%  2d3h   ?
`)
}

// Status is the first thing that matters now: a dead or unread login, a
// spent meter, the router draining it, its holder's reset choice, active,
// then the router's refusal in its own words. A row with no verdict says
// what the CLI's own check says.
func TestStatusTableStatusSaysWhatMattersNow(t *testing.T) {
	day := 24 * time.Hour
	row := func(id string, edit func(*srUsageRow)) srUsageRow {
		r := tableClaudeRow(id, "max 20x", 40, 20, 3*day)
		edit(&r)
		return r
	}
	rows := []srUsageRow{
		row("revoked", func(r *srUsageRow) { r.revokedSince = time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC) }),
		row("failed", func(r *srUsageRow) { r.err = errors.New("Claude OAuth refresh failed: invalid_grant") }),
		row("throttled", func(r *srUsageRow) { r.usageThrottled, r.windows = true, nil }),
		row("drained", func(r *srUsageRow) {
			r.verdict = &selectacct.NewSessionVerdict{Eligible: true, Reason: selectacct.VerdictBurndown, Burndown: true, LiveSessions: 1, AllowedSessions: 3}
		}),
		row("chosen-fable", func(r *srUsageRow) {
			r.resetChoice = &selectacct.ResetChoice{Meter: selectacct.ResetChoiceFable, Order: 1}
			r.verdict = &selectacct.NewSessionVerdict{Eligible: true, Reason: selectacct.VerdictChosen, AllowedSessions: 20}
		}),
		row("chosen-week", func(r *srUsageRow) {
			r.resetChoice = &selectacct.ResetChoice{Meter: selectacct.ResetChoiceWeek, Order: 2}
			r.active = true
		}),
		row("active", func(r *srUsageRow) { r.active = true }),
		row("reserved", func(r *srUsageRow) {
			r.verdict = &selectacct.NewSessionVerdict{Reason: selectacct.VerdictBelowReserve}
		}),
		row("full", func(r *srUsageRow) {
			r.verdict = &selectacct.NewSessionVerdict{Reason: selectacct.VerdictAtCap, AtCap: true, LiveSessions: 2, AllowedSessions: 2}
		}),
		row("no-verdict", func(r *srUsageRow) {
			// A 5h nearly spent: the CLI's own check refuses it.
			r.verdict = nil
			r.windows = append(r.windows, accounts.UsageWindow{Name: "5h", UsedPercent: 99, LimitWindowSeconds: 5 * 3600, ResetAfterSeconds: 3600})
			r.score = scoreFromWindows(r.email, r.windows)
		}),
		row("steady", func(*srUsageRow) {}),
	}
	got := renderUsageTable(t, "120", rows)
	assertUsageTable(t, "statuses", usageTableBlock(t, got, "Claude · "), `Claude · Max 20x ($200) · % left
Account       Week  Fable  5h  Rolls  Resets  Status
────────────  ────  ─────  ──  ─────  ──────  ───────────────
revoked        60%    80%      3d     ?       revoked
failed         60%    80%      3d     ?       error
throttled                             ?       usage throttled
drained        60%    80%      3d     ?       draining 1/3
chosen-fable   60%    80%      3d     ?       chosen Fable #1
chosen-week    60%    80%      3d     ?       chosen week #2
active         60%    80%      3d     ?       active
reserved       60%    80%      3d     ?       below reserve
full           60%    80%      3d     ?       at cap 2/2
no-verdict     60%    80%  1%  3d     ?       not routable
steady         60%    80%      3d     ?
`)
}

// The Codex table names each plan by its price tier from one table; a string
// it does not know prints as the usage answer gave it.
func TestStatusTableCodexNamesEachPlan(t *testing.T) {
	day := 24 * time.Hour
	var rows []srUsageRow
	for i, plan := range []string{"prolite", "pro", "promax", "go", "plus", "free", "edu"} {
		rows = append(rows, tableCodexRow(string(rune('a'+i))+"@example.com", plan, float64(10*i), time.Duration(i+1)*day))
	}
	assertUsageTable(t, "mixed", usageTableBlock(t, renderUsageTable(t, "120", rows), "Codex · "), `Codex · % left
Account        Plan        Week  Rolls
─────────────  ──────────  ────  ─────
a@example.com  Pro 100     100%  1d
b@example.com  Pro 200      90%  2d
c@example.com  Pro 500      80%  3d
d@example.com  Go ($8)      70%  4d
e@example.com  Plus ($20)   60%  5d
f@example.com  Free         50%  6d
g@example.com  edu          40%  7d
`)
	uniform := []srUsageRow{tableCodexRow("a@example.com", "pro", 20, 3*day), tableCodexRow("b@example.com", "pro", 100, 5*time.Hour)}
	uniform[0].active = true
	assertUsageTable(t, "uniform", usageTableBlock(t, renderUsageTable(t, "120", uniform), "Codex · "), `Codex · Pro 200 · % left
Account        Week  Rolls  Status
─────────────  ────  ─────  ────────
a@example.com   80%  3d     active
b@example.com    0%  5h     week out
`)
	mixed := []srUsageRow{tableCodexRow("a@example.com", "pro", 20, 3*day), tableCodexRow("b@example.com", "free", 60, day)}
	if block := usageTableBlock(t, renderUsageTable(t, "120", mixed), "Codex · "); !strings.Contains(block, "a@example.com  Pro 200") || !strings.Contains(block, "b@example.com  Free") {
		t.Fatalf("Pro 200 and Free in a Plan column:\n%s", block)
	}
}

// A server from before §113 publishes "max" alone, which names no price; one
// since publishes the multiple its credential's tier names.
func TestStatusTableNamesAServersMaxPlan(t *testing.T) {
	for plan, want := range map[string]string{"max": "Claude · Max · % left", "max 20x": "Claude · Max 20x ($200) · % left", "max 5x": "Claude · Max 5x ($100) · % left"} {
		body := `[{"id":"alpha","provider":"claude","auth_mode":"oauth","auth_checked":true,"auth_valid":true,"plan_type":"` + plan + `",` +
			`"windows":[{"Name":"7d","UsedPercent":10,"LimitWindowSeconds":604800,"ResetAfterSeconds":86400}]}]`
		var statuses []remoteServerUsageStatus
		if err := json.Unmarshal([]byte(body), &statuses); err != nil {
			t.Fatal(err)
		}
		got := renderUsageTable(t, "120", usageRowsFromServerUsageStatuses(statuses))
		if block := usageTableBlock(t, got, "Claude · "); !strings.HasPrefix(block, want+"\n") {
			t.Fatalf("plan_type %q: title %q, want %q", plan, strings.SplitN(block, "\n", 2)[0], want)
		}
	}
}

// `sr status --json` keeps the plan string a row carries, never the table's
// label, and nothing else in it moved: the six accounts above give the JSON
// the tree before §113 gave them, byte for byte (the server's plan_type is
// "max 20x" there too).
func TestStatusJSONOfTheTableFixtureIsUnchanged(t *testing.T) {
	body, err := os.ReadFile("testdata/sr_status_grid_usage_status.json")
	if err != nil {
		t.Fatal(err)
	}
	var statuses []remoteServerUsageStatus
	if err := json.Unmarshal(body, &statuses); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	if err := writeSRStatusJSON(&out, usageRowsFromServerUsageStatuses(statuses), "team", now); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/sr_status_grid_status.json")
	if err != nil {
		t.Fatal(err)
	}
	if out.String() != string(want) {
		t.Fatalf("sr status --json changed.\n--- want\n%s--- got\n%s", want, out.String())
	}
}

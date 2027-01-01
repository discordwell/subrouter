package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agy"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/selectacct"
)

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
		authChecked: true, authValid: true, windows: windows, headroom: leastLeft(windows),
		costTier: "plan", costTierRank: 1, extraUsage: &accounts.ExtraUsageInfo{},
		verdict: &selectacct.NewSessionVerdict{Eligible: true, Reason: selectacct.VerdictEligible},
	}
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

// The six accounts of the owner's 2026-11-28 table (renamed), as a server
// publishes them, through `sr status`: each meter's percent once, the roll
// once, Fable's own time only where it rolls apart from the week (delta), a
// 5h column because one row read its 5h, no Tier or Extra usage column
// because every row is on its plan with paid usage off, and no "used" in Resets.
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
foxtrot                7%    80%              1d1h   1 Fable 3/9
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
foxtrot                7%    80%              1d1h   1 Fable
`},
	} {
		t.Run(tc.width, func(t *testing.T) {
			t.Setenv("COLUMNS", tc.width)
			got, err := runSRStatusAgainstFixture(t, []string{"status"}, "testdata/sr_status_grid_usage_status.json")
			if err != nil {
				t.Fatal(err)
			}
			if block := usageTableBlock(t, got, "Claude · "); block != tc.want {
				t.Errorf("--- want\n%s--- got\n%s", tc.want, block)
			}
			assertUsageGridLineWidths(t, got, mustAtoi(t, tc.width))
		})
	}
}

// The owner's layout of 2026-11-28: a column is there only when it says something that the title does not. Plans that differ get one,
// and so do the spend order and paid usage, when an account is not on its plan or has them on. "we do need a 5-hour occasionally just
// to show": it comes with a reading. And Status is the first thing that matters now: a dead or unread login, a spent meter, active, and
// then the router's refusal. A row on which the router gave no verdict says nothing.
func TestStatusTableHasAColumnOnlyWhenItSaysSomething(t *testing.T) {
	const day = 24 * time.Hour
	row := func(id, plan string, week, fable float64, roll time.Duration, edit ...func(*srUsageRow)) srUsageRow {
		r := tableClaudeRow(id, plan, week, fable, roll)
		for _, e := range edit {
			e(&r)
		}
		return r
	}
	refused := func(v selectacct.NewSessionVerdict) func(*srUsageRow) { return func(r *srUsageRow) { r.verdict = &v } }
	fiveHours := func(used float64) func(*srUsageRow) {
		return func(r *srUsageRow) {
			r.windows = append(r.windows, accounts.UsageWindow{Name: "5h", UsedPercent: used, LimitWindowSeconds: 5 * 3600, ResetAfterSeconds: 3600})
		}
	}
	for _, c := range []struct {
		width string
		rows  []srUsageRow
		want  string
	}{
		{"120", []srUsageRow{row("alpha", "max 20x", 10, 0, 6*day+time.Hour), row("bravo", "max 20x", 30, 20, 2*day+3*time.Hour)}, `Claude · Max 20x ($200) · % left
Account  Week  Fable  Rolls  Resets
───────  ────  ─────  ─────  ──────
alpha     90%   100%  6d1h   ?
bravo     70%    80%  2d3h   ?
`},
		{"120", []srUsageRow{row("alpha", "max 20x", 10, 0, 6*day+time.Hour), row("bravo", "max 5x", 30, 20, 2*day+3*time.Hour), row("charlie", "pro", 90, 50, 20*time.Hour)}, `Claude · % left
Account  Plan            Week  Fable  Rolls  Resets
───────  ──────────────  ────  ─────  ─────  ──────
alpha    Max 20x ($200)   90%   100%  6d1h   ?
bravo    Max 5x ($100)    70%    80%  2d3h   ?
charlie  Pro ($20)        10%    50%  20h    ?
`},
		{"160", []srUsageRow{
			row("alpha", "max 20x", 10, 0, 6*day+time.Hour, func(r *srUsageRow) {
				r.extraUsage = &accounts.ExtraUsageInfo{IsEnabled: true, MonthlyLimit: srFloatPtr(5000), UsedCredits: srFloatPtr(1250)}
			}),
			row("bravo", "max 20x", 30, 20, 2*day+3*time.Hour),
			{email: "key-one", provider: accounts.ProviderClaude, authMode: accounts.AuthModeAPIKey, planType: "api key",
				costTier: "api-credits", costTierRank: 2, creditsExhaustedUntil: time.Now().Add(3*time.Hour + 5*time.Minute + 30*time.Second)},
		}, `Claude · % left · spend order: plan > API key, extra usage (pay_when_plans_are_spent) > 503
Account  Plan            Week  Fable  Rolls  Resets  Status                       Spend          Extra usage
───────  ──────────────  ────  ─────  ─────  ──────  ───────────────────────────  ─────────────  ─────────────
alpha    Max 20x ($200)   90%   100%  6d1h   ?                                    1 plan         $12.50/$50.00
bravo    Max 20x ($200)   70%    80%  2d3h   ?                                    1 plan         off
key-one  API key                                     credit spent, probe in 3h5m  2 api credits
`},
		{"120", []srUsageRow{
			row("revoked", "max 20x", 40, 20, 3*day, func(r *srUsageRow) { r.revokedSince = time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC) }),
			row("failed", "max 20x", 40, 20, 3*day, func(r *srUsageRow) { r.err = errors.New("Claude OAuth refresh failed: invalid_grant") }),
			row("throttled", "max 20x", 40, 20, 3*day, func(r *srUsageRow) { r.usageThrottled, r.windows = true, nil }),
			row("models-out", "max 20x", 40, 100, 3*day, func(r *srUsageRow) {
				r.windows = append(r.windows, accounts.UsageWindow{Name: "opus-weekly", Feature: "claude-opus", UsedPercent: 100, LimitWindowSeconds: 7 * 86400, ResetAfterSeconds: r.windows[0].ResetAfterSeconds})
			}),
			row("active", "max 20x", 40, 20, 3*day, func(r *srUsageRow) { r.active = true }),
			row("reserved", "max 20x", 40, 20, 3*day, refused(selectacct.NewSessionVerdict{Reason: selectacct.VerdictHoldout})),
			row("full", "max 20x", 40, 20, 3*day, refused(selectacct.NewSessionVerdict{Reason: selectacct.VerdictAtCap, AtCap: true, LiveSessions: 2, AllowedSessions: 2})),
			row("no-verdict", "max 20x", 40, 20, 3*day, fiveHours(99)), // the router would refuse it, and did not say so
			row("steady", "max 20x", 40, 20, 3*day),
		}, `Claude · Max 20x ($200) · % left
Account     Week  Fable  Opus  5h  Rolls  Resets  Status
──────────  ────  ─────  ────  ──  ─────  ──────  ───────────────
revoked      60%    80%            3d     ?       revoked
failed       60%    80%            3d     ?       error
throttled                                 ?       usage throttled
models-out   60%     0%    0%      3d     ?       Fable/Opus out
active       60%    80%            3d     ?       active
reserved     60%    80%            3d     ?       holdout
full         60%    80%            3d     ?       at cap 2/2
no-verdict   60%    80%        1%  3d     ?
steady       60%    80%            3d     ?
`},
	} {
		t.Setenv("COLUMNS", c.width)
		t.Setenv("NO_COLOR", "1")
		var out bytes.Buffer
		displayUsageRows(&out, "sr", c.rows, false)
		if got := usageTableBlock(t, out.String(), "Claude · "); got != c.want {
			t.Errorf("--- want\n%s--- got\n%s", c.want, got)
		}
	}
}

// Scripts read `sr status --json`: the two recorded pools give these bytes. Its
// plan is the string that a row carries, never the table's label, and a field
// that nobody knows is null and not left out.
func TestStatusJSONOfTheTableFixtureIsUnchanged(t *testing.T) {
	var statuses []proxy.AccountUsageStatus
	for _, path := range []string{"testdata/sr_status_grid_usage_status.json", srStatusUsageFixture} {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var pool []proxy.AccountUsageStatus
		if err := json.Unmarshal(body, &pool); err != nil {
			t.Fatal(err)
		}
		statuses = append(statuses, pool...)
	}
	var out bytes.Buffer
	if err := writeSRStatusJSON(&out, usageRowsFromServerUsageStatuses(statuses), time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC), nil, "", agy.Usage{}); err != nil {
		t.Fatal(err)
	}
	requireGolden(t, "sr_status_grid_status.json", out.String())
}

// A seat that is paid by use has one meter, its workspace's spend cap, and OpenAI may say "reached" with no figures. What
// internal/accounts makes of that has to read as a spent account here, or a switch goes to it.
func TestASpendCapWithoutFiguresIsSpent(t *testing.T) {
	openAI := &http.Client{Transport: srRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return srJSONResponse(req, http.StatusOK, `{"plan_type":"self_serve_business_usage_based","rate_limit":null,"spend_control":{"reached":true,"individual_limit":null}}`), nil
	})}
	read, err := accounts.FetchCodexUsageDetails(t.Context(), openAI, accounts.Account{ID: "capped@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "test-token"})
	if err != nil {
		t.Fatal(err)
	}
	row := usageRowsFromServerUsageStatuses([]proxy.AccountUsageStatus{{AccountStatus: proxy.AccountStatus{ID: "capped@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth}, Windows: read.Windows}})[0]
	if err := ensureUsageRowSwitchable("sr", row); err == nil || !strings.Contains(err.Error(), "spend cap reached") {
		t.Errorf("a switch to it is refused with %v, want the spend cap", err)
	}
	if state := srStatusAccountState(row); state != srStatusStateCooked {
		t.Errorf("its state is %s, want %s", state, srStatusStateCooked)
	}
}

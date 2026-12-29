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
	"github.com/discordwell/subrouter/internal/proxy"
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
		authChecked: true, authValid: true, windows: windows, headroom: leastLeft(windows),
		costTier: "plan", costTierRank: 1, extraUsage: &accounts.ExtraUsageInfo{},
		verdict: &selectacct.NewSessionVerdict{Eligible: true, Reason: selectacct.VerdictEligible},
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
			assertUsageTable(t, "COLUMNS="+tc.width, usageTableBlock(t, got, "Claude · "), tc.want)
			assertUsageGridLineWidths(t, got, mustAtoi(t, tc.width))
		})
	}
}

// Plans that differ get a Plan column, each named with its price, and the
// title names none. The owner's table above has one plan for every row.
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
}

// The cost tier and the spend order say something only when an account is
// not on its plan; paid usage only when an account has it on. The owner's table
// above has neither.
func TestStatusTableShowsSpendAndPaidUsageOnlyWhenTheyDiffer(t *testing.T) {
	day := 24 * time.Hour
	on := tableClaudeRow("alpha", "max 20x", 10, 0, 6*day+time.Hour)
	on.extraUsage = &accounts.ExtraUsageInfo{IsEnabled: true, MonthlyLimit: srFloatPtr(5000), UsedCredits: srFloatPtr(1250)}
	key := srUsageRow{email: "key-one", provider: accounts.ProviderClaude, authMode: accounts.AuthModeAPIKey, planType: "api key",
		costTier: "api-credits", costTierRank: 2, creditsExhaustedUntil: time.Now().Add(3*time.Hour + 5*time.Minute + 30*time.Second)}
	rows := []srUsageRow{on, tableClaudeRow("bravo", "max 20x", 30, 20, 2*day+3*time.Hour), key}
	assertUsageTable(t, "an API key and paid usage", usageTableBlock(t, renderUsageTable(t, "160", rows), "Claude · "),
		`Claude · % left · spend order: plan > API credits > 503 (paid extra usage is never used)
Account  Plan            Week  Fable  Rolls  Resets  Status                       Spend          Extra usage
───────  ──────────────  ────  ─────  ─────  ──────  ───────────────────────────  ─────────────  ─────────────
alpha    Max 20x ($200)   90%   100%  6d1h   ?                                    1 plan         $12.50/$50.00
bravo    Max 20x ($200)   70%    80%  2d3h   ?                                    1 plan         off
key-one  API key                                     credit spent, probe in 3h5m  2 api credits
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
// spent meter, active,
// then the router's refusal in its own words. A row with no verdict says
// nothing.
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
		row("models-out", func(r *srUsageRow) {
			roll := r.windows[0].ResetAfterSeconds
			r.windows[1].UsedPercent = 100
			r.windows = append(r.windows, accounts.UsageWindow{Name: "opus-weekly", Feature: "claude-opus", UsedPercent: 100, LimitWindowSeconds: 7 * 86400, ResetAfterSeconds: roll})
		}),
		row("active", func(r *srUsageRow) { r.active = true }),
		row("reserved", func(r *srUsageRow) {
			r.verdict = &selectacct.NewSessionVerdict{Reason: selectacct.VerdictHoldout}
		}),
		row("full", func(r *srUsageRow) {
			r.verdict = &selectacct.NewSessionVerdict{Reason: selectacct.VerdictAtCap, AtCap: true, LiveSessions: 2, AllowedSessions: 2}
		}),
		row("no-verdict", func(r *srUsageRow) {
			// A 5h nearly spent. The router would refuse it, but it did not say so.
			r.windows = append(r.windows, accounts.UsageWindow{Name: "5h", UsedPercent: 99, LimitWindowSeconds: 5 * 3600, ResetAfterSeconds: 3600})
		}),
		row("steady", func(*srUsageRow) {}),
	}
	got := renderUsageTable(t, "120", rows)
	assertUsageTable(t, "statuses", usageTableBlock(t, got, "Claude · "), `Claude · Max 20x ($200) · % left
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
`)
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
	if err := writeSRStatusJSON(&out, usageRowsFromServerUsageStatuses(statuses), "", time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)); err != nil {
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

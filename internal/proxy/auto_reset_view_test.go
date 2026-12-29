package proxy

import (
	"cmp"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// autoResetRows is what the usage page says of automatic resets, by account.
func autoResetRows(t *testing.T, server Server) map[string]*AutoResetStatus {
	t.Helper()
	page := httptest.NewRecorder()
	server.Handler().ServeHTTP(page, loopbackAdminRequest(http.MethodGet, "/_subrouter/usage-status?snapshot=1", nil))
	var rows []struct {
		ID        string           `json:"id"`
		AutoReset *AutoResetStatus `json:"auto_reset"`
	}
	if err := json.Unmarshal(page.Body.Bytes(), &rows); err != nil {
		t.Fatalf("usage-status %d: %v %.300s", page.Code, err, page.Body)
	}
	out := map[string]*AutoResetStatus{}
	for _, row := range rows {
		out[row.ID] = row.AutoReset
	}
	return out
}

// `sr status` reads there whether the daemon uses resets by itself, whether a claim runs now, and what it decided last and by
// which rule. Nothing was decided for an account that met no limit, or where resets are not used. The page also says from when a
// saved reset goes at any limit (expiry_window in OPERATING.md).
func TestUsageStatusCarriesTheAutoResetModeAndTheLastDecision(t *testing.T) {
	for _, mode := range []AutoResetMode{AutoResetReal, AutoResetOff} {
		setAutoResetForTest(t, mode)
		setAutoResetWorthForTest(t, true)
		f := newClaudeClaimFake(t, heldWeek())
		f.hold = make(chan struct{})
		d := f.daemon(t, "")
		d.server.AccountRef.SetUsageHistory(claudeWeekBurns(t, map[string]float64{"spare": 1.5}))
		d.pinSession("conversation", "held")
		f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
		answered := make(chan claudeAnswer, 1)
		go func() { answered <- d.ask("conversation", opusModel, nil) }()
		if mode == AutoResetReal {
			waitClaiming(t, f)
			if during := autoResetRows(t, d.server)["held"]; during == nil || !during.Claiming {
				t.Errorf("while a claim runs the row says %+v", during)
			}
		}
		close(f.hold)
		<-answered
		settle(t, d.server)
		rows := autoResetRows(t, d.server)
		held, spare := rows["held"], rows["spare"]
		if held == nil || spare == nil || held.Mode != mode.String() || !held.NearEmpty || !held.Worth || held.Claiming || spare.Mode != mode.String() || spare.Last != nil || (held.Last == nil) != (mode == AutoResetOff) {
			t.Fatalf("resets are %s, and the rows say %+v and %+v", mode, held, spare)
		}
		if resets := claimRows(t, d.server)["held"].Resets; len(resets) == 0 || resets[0].ExpiryWindow == nil || resets[0].ExpiryWindow.Why == "" {
			t.Errorf("resets are %s, and of the next one the page says %+v", mode, resets)
		}
		if held.Last == nil {
			continue
		}
		last, rule := *held.Last, cmp.Or(held.Last.Rule, &AutoResetRule{})
		said, _ := json.Marshal(last)
		if last.Verdict != AutoResetClaimed || last.Kind != "week" || last.Reset != "week_reset_0" || last.At.IsZero() {
			t.Errorf("after a claim the row says %s", said)
		}
		if rule.DecidedBy != AutoResetByValue || rule.Need != ResetNeedYes || !rule.Pressure.atLeast(1.4) ||
			rule.Value == nil || *rule.Value < resetValueFloor || rule.HoursToRoll == nil || math.Abs(*rule.HoursToRoll-72) > 1 {
			t.Errorf("after a claim with three days to go the row says %s, want what decided it", said)
		}
	}
}

// A new installation claims nothing by itself (claim_resets). Until 2026-12-28 its status promised a claim all the same.
func TestNobodyIsPromisedAClaimWhereClaimsAreOff(t *testing.T) {
	for _, mode := range []AutoResetMode{AutoResetOff, AutoResetReal} {
		setAutoResetForTest(t, mode)
		f := newClaudeClaimFake(t, map[string]*claudeClaimProfile{
			"held": {week: 100, fable: 20, grants: []bool{false}, ends: time.Now().Add(48 * time.Hour), roll: 72 * time.Hour},
		})
		page := httptest.NewRecorder()
		f.daemon(t, "").server.Handler().ServeHTTP(page, loopbackAdminRequest(http.MethodGet, BudgetPath, nil))
		var report BudgetReport
		if err := json.Unmarshal(page.Body.Bytes(), &report); err != nil || len(report.Accounts) != 1 {
			t.Fatalf("%v %.300s", err, page.Body)
		}
		if why := report.Accounts[0].Why; strings.Contains(why, "is claimed") != (mode == AutoResetReal) {
			t.Errorf("claims are %s, and the page says %q", mode, why)
		}
	}
}

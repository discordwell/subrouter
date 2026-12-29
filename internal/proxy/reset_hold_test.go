package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// What Anthropic's usage page says of saved resets, for held_resets_test.go.

// cedarEmberBlock is an eligible block holding grants, the first of them next.
func cedarEmberBlock(grants ...map[string]any) string {
	raw, _ := json.Marshal(map[string]any{
		"eligible": true, "ineligible_reason": nil, "at_limit": false, "exhausted": []string{},
		"grants": grants, "next_grant_id": grants[0]["id"],
	})
	return string(raw)
}

func resetGrant(id string, total, left int, ends time.Time, clears ...string) map[string]any {
	return map[string]any{"id": id, "resets_total": total, "resets_left": left, "ends_at": ends.UTC().Format(time.RFC3339),
		"clears": clears, "paused": false, "usable_now": false, "use_requires_limit": true}
}

// fableGrant gives back Fable alone, weekGrant the five hours too, as in October, and
// decemberWeekGrant the week and Fable.
func fableGrant(left int, ends time.Time) map[string]any {
	return resetGrant("fable_5_2_launch", left, left, ends, "seven_day_overage_included")
}

func weekGrant(left int, ends time.Time) map[string]any {
	return resetGrant("opus_5_5_launch", 1, left, ends, "five_hour", "seven_day", "seven_day_overage_included")
}

func decemberWeekGrant(left int, ends time.Time) map[string]any {
	return resetGrant("week_reset", 1, left, ends, "seven_day", "seven_day_overage_included")
}

func fableGrantEnds(now time.Time) time.Time {
	return now.Add(119 * 24 * time.Hour).UTC().Truncate(time.Second)
}

// resetHoldUsage is an account's usage page with weekUsed of its week used, three days
// before the roll, and block, if any.
func resetHoldUsage(now time.Time, weekUsed float64, block string) string {
	if block != "" {
		block = `"cedar_ember":` + block
	}
	return claudeUsageJSON(now, 10, 3*time.Hour, weekUsed, 72*time.Hour, block)
}

// resetRows is usage-status as another machine reads it.
func resetRows(t *testing.T, box Server) (body []byte, status int) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, remotePoolUsagePath, nil)
	req.Header.Set("Authorization", "Bearer admin")
	recorder := httptest.NewRecorder()
	if box.Handler().ServeHTTP(recorder, req); recorder.Code != http.StatusOK {
		t.Fatalf("usage-status = %d: %s", recorder.Code, recorder.Body.String())
	}
	return recorder.Body.Bytes(), recorder.Code
}

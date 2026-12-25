package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// rawNormalized is each row's normalized block of a usage-status as JSON
// objects, so a test can tell an omitted field from a zero one.
func rawNormalized(t *testing.T, box Server) map[string]map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, remotePoolUsagePath, nil)
	req.Header.Set("Authorization", "Bearer admin")
	recorder := httptest.NewRecorder()
	box.Handler().ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("usage-status = %d: %s", recorder.Code, recorder.Body.String())
	}
	var rows []struct {
		ID         string         `json:"id"`
		Normalized map[string]any `json:"normalized"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]any{}
	for _, row := range rows {
		out[row.ID] = row.Normalized
	}
	return out
}

// The owner publishes its measured Fable meter at the top level of an
// account's normalized block, and omits it when the meter is untouched --
// including behind a general week mostly spent, since it is the Fable meter
// alone. No pool entry carries it.
func TestABoxPublishesItsFableMeterAtTheTopLevel(t *testing.T) {
	now := time.Now()
	box, _, _ := claudeUsageBox(t, map[string]string{
		"spent":     claudeUsageJSON(now, 10, 3*time.Hour, 40, 72*time.Hour, claudeFableBucket(now, 60, 72*time.Hour)),
		"untouched": claudeUsageJSON(now, 10, 3*time.Hour, 85, 72*time.Hour, claudeFableBucket(now, 0, 72*time.Hour)),
	}, nil)
	rows := rawNormalized(t, box)
	spent, untouched := rows["spent"], rows["untouched"]
	if spent == nil || untouched == nil || spent["pools"] == nil {
		t.Fatalf("calibration: rows without a normalized block or pools: %v", rows)
	}
	if got := spent["fable_week_spent"]; got != 0.6 {
		t.Fatalf("spent published fable_week_spent %v, want 0.6 (its Fable meter, 60%% used)", got)
	}
	if got, ok := untouched["fable_week_spent"]; ok {
		t.Fatalf("untouched published fable_week_spent %v, want it omitted: its Fable meter is unused", got)
	}
	for key, pool := range spent["pools"].(map[string]any) {
		if got, ok := pool.(map[string]any)["fable_week_spent"]; ok {
			t.Fatalf("pool %q published fable_week_spent %v; the meter is published at the top level only", key, got)
		}
	}
}

package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// PATCHES §52. A box account's Fable pool entry was published fresh:false
// under a fresh account (the scheduler stamps Fresh on the account score
// only), and the laptop's peer scoring drops a row whose entry reads stale.
// Every box account with a Fable bucket was excluded from every Fable ranking
// the laptop ran.

// claudeFableBucket is the usage endpoint's Fable bucket, which the box scores
// as the claudefable pool.
func claudeFableBucket(now time.Time, used float64, reset time.Duration) string {
	return `"seven_day_oauth_apps":{"utilization":` + strconv.FormatFloat(used, 'f', -1, 64) +
		`,"resets_at":"` + now.Add(reset).UTC().Format(time.RFC3339) + `"}`
}

func readUsageRows(t *testing.T, box Server) []remotePoolAccountUsage {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, remotePoolUsagePath, nil)
	req.Header.Set("Authorization", "Bearer admin")
	recorder := httptest.NewRecorder()
	box.Handler().ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("usage-status = %d: %s", recorder.Code, recorder.Body.String())
	}
	var rows []remotePoolAccountUsage
	if err := json.Unmarshal(recorder.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

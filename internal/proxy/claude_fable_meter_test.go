package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
)

// claudeFableBucket is the usage endpoint's Fable bucket, which the box scores
// as the claudefable pool.
func claudeFableBucket(now time.Time, used float64, reset time.Duration) string {
	return fmt.Sprintf(`"seven_day_oauth_apps":{"utilization":%v,"resets_at":%q}`, used, now.Add(reset).UTC().Format(time.RFC3339))
}

// Anthropic's page tells of Fable in two places, and the row in its limits counts where there is one (PATCHES §64). What
// is used of it is in the list of a daemon's accounts for srq, which shows it unless it is missing, and another daemon
// goes by the word of whether a new chat of Fable may come. It passed over each account whose Fable was not marked as
// fresh, and that was every one (PATCHES §52).
func TestTheListOfAccountsTellsOfTheirFable(t *testing.T) {
	now := time.Now()
	usage := func(bucket, row float64) string {
		extra := claudeFableBucket(now, bucket, 100*time.Hour)
		if row >= 0 {
			extra += fmt.Sprintf(`,"limits":[{"kind":"weekly_scoped","group":"weekly","percent":%v,"resets_at":%q,"scope":{"model":{"display_name":"Fable"}}}]`, row, now.Add(100*time.Hour).UTC().Format(time.RFC3339))
		}
		return claudeUsageJSON(now, 10, 150*time.Minute, 20, 100*time.Hour, extra)
	}
	box, _, _ := claudeUsageBox(t, map[string]string{"row-spent": usage(0, 100), "row-left": usage(100, 10), "no-row": usage(100, -1), "unused": usage(0, -1)}, nil)
	request, page := httptest.NewRequest(http.MethodGet, remotePoolUsagePath, nil), httptest.NewRecorder()
	request.Header.Set("Authorization", "Bearer admin")
	box.Handler().ServeHTTP(page, request)
	var rows []struct {
		ID         string
		Normalized struct {
			Used  *float64 `json:"fable_week_spent"`
			Pools map[string]struct {
				Fresh      bool
				NewSession struct{ Eligible bool } `json:"new_session"`
			}
		}
	}
	if err := json.Unmarshal(page.Body.Bytes(), &rows); err != nil || len(rows) != 4 {
		t.Fatalf("%d %v: %s", page.Code, err, page.Body)
	}
	for _, row := range rows {
		used, fable := "nothing", row.Normalized.Pools[selectacct.ModelKey(models.Fable)]
		if row.Normalized.Used != nil {
			used = fmt.Sprint(*row.Normalized.Used)
		}
		want := map[string]string{"row-spent": "1 false", "row-left": "0.1 true", "no-row": "1 false", "unused": "nothing true"}[row.ID]
		if got := fmt.Sprint(used, " ", fable.NewSession.Eligible); got != want || !fable.Fresh {
			t.Errorf("%s: %s of its Fable is used and a chat may come: %s, want %s, fresh: %v", row.ID, used, got, want, fable.Fresh)
		}
	}
}

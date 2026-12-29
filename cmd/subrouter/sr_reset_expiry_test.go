package main

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
)

// The Resets cell of a row as a daemon sends it. A reset that nobody read is never "none", and one that gives back only the Fable limit
// never reads as a week. The soonest date that was read stands beside the count, a date that was not read is not "no date", a count known
// from a claim alone ends in "^", and one that could not be read again says how old it is. A narrow table drops the date alone.
func TestTheResetCellSaysWhatWasRead(t *testing.T) {
	soon, late := time.Date(2026, 12, 14, 9, 13, 0, 0, time.UTC), time.Date(2027, 3, 9, 7, 59, 0, 0, time.UTC)
	date := " " + soon.Local().Format("1/2")
	credits := func(resets string) string {
		return `"provider":"codex","complimentary_reset":{"known":true,"available":true,"remaining":3,"source":"rate_limit_reset_credits"},"resets":[` + resets + `]`
	}
	dated := func(expires time.Time) string {
		return `{"kind":"codex_rate_limits","count":1,"expiry":"read","expires_at":"` + expires.Format(time.RFC3339) + `"}`
	}
	claude := func(info string) string {
		return `"provider":"claude","complimentary_reset":{"known":true,"source":"cedar_ember",` + info + `}`
	}
	held := func(left, fable int, eligible bool, more string) string {
		return claude(fmt.Sprintf(`"eligible":%t,"remaining":%d,"total":%d,"remaining_by_kind":{"fable":%d}%s`, eligible, left, left, fable, more))
	}
	ends := `,"expires_at":"` + soon.Format(time.RFC3339) + `"`
	for _, test := range []struct{ row, want, narrow string }{
		{credits(dated(soon.AddDate(0, 0, 7)) + `,` + dated(soon) + `,{"kind":"codex_rate_limits","count":1,"expiry":"not_read"}`), "3 left" + date, "3 left" + date},
		{credits(`{"kind":"codex_rate_limits","count":3,"expiry":"not_read"}`), "3 left", "3 left"},
		{credits("") + `,"resets_from_claim":true`, "3 left^", "3 left^"},
		{`"provider":"codex"`, "unknown", "unknown"},
		{`"provider":"codex","complimentary_reset":{"known":true,"available":true}`, "avail", "avail"},
		{`"provider":"codex","complimentary_reset":{"known":true,"consumed":true}`, "", ""},
		{`"provider":"codex","complimentary_reset":{"known":true,"eligible":false}`, "not elig", "not elig"},
		{held(1, 0, true, ends), "1 left" + date, "1 left"},
		{held(2, 2, true, ends), "2 Fable" + date, "2 Fable"},
		{held(1, 1, true, ends) + `,"resets_from_claim":true`, "1 Fable" + date + "^", "1 Fable^"},
		{held(1, 1, true, ends+`,"read_at":"`+time.Now().Add(-150*time.Minute).Format(time.RFC3339)+`"`), "1 Fable" + date + ", read 2h ago", "1 Fable"},
		// The Fable reset ends first, and the date is the week's.
		{held(2, 1, true, `,"week_held_until":"`+late.Format(time.RFC3339)+`"`+ends), "1 +1F " + late.Local().Format("1/2"), "1 +1F"},
		{held(1, 0, false, `,"ineligible_reason":"surface"`+ends), "1 left !elig", "not elig"},
		{`"provider":"claude"`, "?", "?"},
		{`"provider":"claude","complimentary_reset":{"known":false,"source":"cedar_ember"}`, "?", "?"},
		{claude(`"status":"unreadable"`), "n/a", "n/a"},
		{claude(`"eligible":true,"remaining":0,"total":1,"consumed":true`), "", ""},
		{claude(`"eligible":true,"remaining":0,"total":1`) + `,"resets_from_claim":true`, "0^", "0^"},
		{claude(`"eligible":false,"ineligible_reason":"no_grant"`), "", ""},
		{claude(`"eligible":false,"ineligible_reason":"tier"`), "not elig", "not elig"},
	} {
		var statuses []proxy.AccountUsageStatus
		if err := json.Unmarshal([]byte(`[{"id":"a","auth_mode":"oauth","source":"peer","auth_checked":true,"auth_valid":true,`+test.row+`}]`), &statuses); err != nil {
			t.Fatal(err)
		}
		row := usageRowsFromServerUsageStatuses(statuses)[0]
		if got, narrow := usageGridCells["Reset"](row).Text, usageGridCells["ResetShort"](row).Text; got != test.want || narrow != test.narrow {
			t.Errorf("the cell says %q and %q, want %q and %q, of %s", got, narrow, test.want, test.narrow, test.row)
		}
	}
}

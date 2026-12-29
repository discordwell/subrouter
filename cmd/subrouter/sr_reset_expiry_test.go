package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
)

// The 1x reset cell of a row that a daemon sent. The soonest date that was read
// stands beside the count, and a date that was not read is not "no date"
// (PATCHES §91.2). A count known from a claim alone, which nobody has read
// since, ends in "^" (§102), and one that could not be read again says how old
// it is (§171.1).
func TestTheResetCellSaysWhatWasRead(t *testing.T) {
	soon := time.Date(2026, 12, 14, 9, 13, 0, 0, time.UTC)
	date := soon.Local().Format("1/2")
	credits := func(resets string) string {
		return `"provider":"codex","complimentary_reset":{"known":true,"available":true,"remaining":3,"source":"rate_limit_reset_credits"},"resets":[` + resets + `]`
	}
	dated := func(expires time.Time) string {
		return `{"kind":"codex_rate_limits","count":1,"expiry":"read","expires_at":"` + expires.Format(time.RFC3339) + `"}`
	}
	fable := `"provider":"claude","complimentary_reset":{"known":true,"available":true,"eligible":true,"remaining":1,"source":"cedar_ember",` +
		`"expires_at":"` + soon.Format(time.RFC3339) + `","remaining_by_kind":{"fable":1}}`
	for want, row := range map[string]string{
		"3 left " + date:                    credits(dated(soon.AddDate(0, 0, 7)) + `,` + dated(soon) + `,{"kind":"codex_rate_limits","count":1,"expiry":"not_read"}`),
		"3 left":                            credits(`{"kind":"codex_rate_limits","count":3,"expiry":"not_read"}`),
		"3 left^":                           credits("") + `,"resets_from_claim":true`,
		"1 Fable " + date:                   fable,
		"1 Fable " + date + "^":             fable + `,"resets_from_claim":true`,
		"1 Fable " + date + ", read 2h ago": strings.Replace(fable, `"known":true`, `"known":true,"read_at":"`+time.Now().Add(-150*time.Minute).Format(time.RFC3339)+`"`, 1),
	} {
		var statuses []proxy.AccountUsageStatus
		if err := json.Unmarshal([]byte(`[{"id":"a","auth_mode":"oauth","source":"peer","auth_checked":true,"auth_valid":true,`+row+`}]`), &statuses); err != nil {
			t.Fatal(err)
		}
		if got := usageGridResetCell(usageRowsFromServerUsageStatuses(statuses)[0]).Text; got != want {
			t.Errorf("the cell says %q, want %q, of %s", got, want, row)
		}
	}
}

package claude

import (
	"encoding/json"
	"testing"
	"time"
)

// The saved resets of an account as `sr`, srq and other machines read them: one entry for each kind and end, in the order in
// which Anthropic uses them. One that is spent or over is none. No resets and nothing read are two answers.
func TestTheSavedResetsThatOthersRead(t *testing.T) {
	grant := func(id string, left int, ends, clears, more string) string {
		return `{"id":"` + id + `","resets_total":2,"resets_left":` + string(rune('0'+left)) + `,"ends_at":` + ends + `,"clears":` + clears + more + `}`
	}
	const (
		needs    = `,"use_requires_limit":true`
		december = `"2026-12-10T22:00:00Z"`
		march    = `"2027-03-09T07:59:00Z"`
		overage  = `["seven_day_overage_included"]`
		all      = `["seven_day","seven_day_overage_included"]`
		aFable   = `{"kind":"fable","count":2,"expires_at":` + march + `,"expiry":"read","gives_back":` + overage + `,"restarts_clock":"measured_no","needs_limit":true,"order":`
	)
	fable := grant("fable_launch", 2, march, overage, needs)
	for grants, want := range map[string]string{
		fable + `,` + grant("week_reset", 1, december, all, needs): `[{"kind":"week","count":1,"expires_at":` + december + `,"expiry":"read","gives_back":` + all +
			`,"restarts_clock":"measured_no","needs_limit":true,"order":1},` + aFable + `2}]`,
		grant("spent", 0, december, all, needs) + `,` + grant("lapsed", 1, `"2026-10-22T16:00:00Z"`, all, needs) + `,` + fable: `[` + aFable + `1}]`,
		grant("early", 1, `null`, `["seven_day"]`, `,"use_requires_limit":false`):                                              `[{"kind":"week","count":1,"expiry":"none_given","gives_back":["seven_day"],"restarts_clock":"measured_no","needs_limit":false,"order":1}]`,
		grant("new", 1, december, `["seven_day_cowork"]`, needs+`,"type":"cowork_boost"`): `[{"kind":"unknown","raw_type":"cowork_boost","count":1,"expires_at":` + december +
			`,"expiry":"read","gives_back":["seven_day_cowork"],"restarts_clock":"unknown","needs_limit":true,"manual_only":true}]`,
		``: `[]`,
	} {
		status, err := ParseResetStatus(json.RawMessage(`{"eligible":true,"grants":[` + grants + `]}`))
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := json.Marshal(ResetInfo(status, time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)).Held); string(got) != want {
			t.Errorf("%s\n is listed as %s\nwant %s", grants, got, want)
		}
	}
	unread, _ := ParseResetStatus(json.RawMessage(`{"eligible":false,"ineligible_reason":"unavailable","grants":[]}`))
	if info := ResetInfo(unread, time.Now()); info == nil || info.Held != nil {
		t.Errorf("a page that Anthropic could not read lists %+v, want no list", info)
	}
}

package claude

import (
	"encoding/json"
	"testing"
)

// What the page shows of paid use. A null auto_reload, as Anthropic answers it, is
// an account that never enrolled: Claude's settings page shows it as off. An object
// must not fail the read.
func TestExtraUsageInfoFromUsage(t *testing.T) {
	for reload, want := range map[string]bool{`null`: false, `false`: false, `{"enabled": true}`: true} {
		for balance, cents := range map[string]float64{`null`: -1, `{"amount_minor": 123, "currency": "USD", "exponent": 2}`: 123} {
			var usage UsageResponse
			body := `{"extra_usage": {"is_enabled": true, "monthly_limit": 5000, "used_credits": 877, "disabled_reason": "out_of_credits"}, "spend": {"balance": ` + balance + `, "auto_reload": ` + reload + `}}`
			if err := json.Unmarshal([]byte(body), &usage); err != nil {
				t.Fatalf("%s: %v", body, err)
			}
			info := ExtraUsageInfoFromUsage(&usage)
			if info == nil || !info.IsEnabled || info.DisabledReason != "out_of_credits" || info.AutoReload == nil || *info.AutoReload != want || (info.CreditsBalance != nil) != (cents >= 0) {
				t.Fatalf("%s reads as %+v", body, info)
			}
			if info.CreditsBalance != nil && float64(*info.CreditsBalance) != cents {
				t.Errorf("%s: the balance reads as %v", body, *info.CreditsBalance)
			}
			if left, ok := info.Remaining(); !ok || left != 5000-877 {
				t.Errorf("%s: %v is left (%v)", body, left, ok)
			}
		}
	}
}

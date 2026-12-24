package claude

import (
	"encoding/json"
	"testing"
)

func TestExtraUsageInfoFromUsageCarriesDisplayMetadata(t *testing.T) {
	body := []byte(`{
		"extra_usage": {
			"is_enabled": true,
			"monthly_limit": 5000,
			"used_credits": 877,
			"utilization": 17.54,
			"disabled_reason": "out_of_credits"
		},
		"spend": {
			"balance": {"amount_minor": 123, "currency": "USD", "exponent": 2},
			"auto_reload": false
		}
	}`)
	var usage UsageResponse
	if err := json.Unmarshal(body, &usage); err != nil {
		t.Fatalf("decode usage response: %v", err)
	}
	info := ExtraUsageInfoFromUsage(&usage)
	if info == nil {
		t.Fatal("expected extra usage info")
	}
	if !info.IsEnabled || info.DisabledReason != "out_of_credits" {
		t.Fatalf("unexpected enablement fields: %+v", info)
	}
	if info.CreditsBalance == nil || *info.CreditsBalance != 123 {
		t.Fatalf("credits balance = %v, want 123 cents", info.CreditsBalance)
	}
	if info.AutoReload == nil || *info.AutoReload {
		t.Fatalf("auto reload = %v, want false", info.AutoReload)
	}
	remaining, ok := info.Remaining()
	if !ok || remaining != 5000-877 {
		t.Fatalf("remaining = %v, %v; want 4123 cents", remaining, ok)
	}
}

// Null auto_reload, as Anthropic answers it, is an account that never enrolled:
// Claude's settings page shows it as off. An object must not fail the read.
func TestExtraUsageInfoFromUsageToleratesNullAndUnexpectedSpendShapes(t *testing.T) {
	for reload, want := range map[string]bool{`null`: false, `{"enabled": true}`: true} {
		var usage UsageResponse
		body := `{"extra_usage": {"is_enabled": true, "monthly_limit": 5000, "used_credits": 1080}, "spend": {"balance": null, "auto_reload": ` + reload + `}}`
		if err := json.Unmarshal([]byte(body), &usage); err != nil {
			t.Fatalf("auto_reload %s: %v", reload, err)
		}
		info := ExtraUsageInfoFromUsage(&usage)
		if info == nil || info.CreditsBalance != nil || info.AutoReload == nil || *info.AutoReload != want {
			t.Errorf("auto_reload %s reads as %+v, want %v and no balance", reload, info, want)
		}
	}
}

package accounts

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// A quota that OpenAI did not say is not an empty one: the account would get
// every new chat.
func TestFetchCodexUsageRejectsUnknownAccountQuota(t *testing.T) {
	for _, test := range []struct{ name, body, want string }{
		{"missing rate limit", `{"plan_type":"pro"}`, ""},
		{"empty rate limit", `{"plan_type":"pro","rate_limit":{}}`, ""},
		{"null utilization", `{"rate_limit":{"primary_window":{"used_percent":null,"limit_window_seconds":18000}}}`, ""},
		{"omitted utilization", `{"rate_limit":{"primary_window":{"limit_window_seconds":18000}}}`, ""},
		{"negative utilization", `{"rate_limit":{"primary_window":{"used_percent":-1}}}`, ""},
		{"over-100 utilization", `{"rate_limit":{"primary_window":{"used_percent":101}}}`, ""},
		{"unknown weekly alongside known session", `{"rate_limit":{"primary_window":{"used_percent":20,"limit_window_seconds":18000},"secondary_window":{"used_percent":null,"limit_window_seconds":604800}}}`, ""},
		{"model quota without account quota", `{"rate_limit":{},"additional_rate_limits":[{"limit_name":"model","rate_limit":{"primary_window":{"used_percent":0}}}]}`, ""},
		{"nothing used", `{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000}}}`, "primary 0"},
		{"reached", `{"rate_limit":{"limit_reached":true,"primary_window":{"used_percent":null}}}`, "reached 100"},
	} {
		details, err := fetchCodexUsageBody(t, test.body)
		if test.want == "" {
			if err == nil || !strings.Contains(err.Error(), "quota is unknown") {
				t.Errorf("%s: details %+v, error %v, want an unknown quota", test.name, details, err)
			}
		} else if got := usedOf(details); err != nil || got != test.want {
			t.Errorf("%s: %q, %v, want %q", test.name, got, err, test.want)
		}
	}
}

// usedOf is each window's name and percent, with the model that it is for.
func usedOf(details CodexUsageDetails) string {
	var said []string
	for _, w := range details.Windows {
		said = append(said, strings.TrimSpace(fmt.Sprint(w.Name, " ", w.UsedPercent, " ", w.Feature)))
	}
	return strings.Join(said, ", ")
}

func TestCodexDisplayWindowsOmitsUnknownModelUtilization(t *testing.T) {
	var usage codexUsageResponse
	if err := json.Unmarshal([]byte(`{"rate_limit":{"primary_window":{"used_percent":20}},"additional_rate_limits":[{"limit_name":"model","rate_limit":{"primary_window":{"used_percent":null}}}]}`), &usage); err != nil {
		t.Fatal(err)
	}
	if windows := usage.displayWindows(); len(windows) != 1 || windows[0].UsedPercent != 20 || windows[0].Feature != "" {
		t.Fatalf("display windows = %+v, want only the known account utilization", windows)
	}
}

// Spark's limit goes by the name of its model. metered_feature is a codename
// that changes.
func TestDisplayWindowsTagsAdditionalLimitsWithFeature(t *testing.T) {
	var usage codexUsageResponse
	if err := json.Unmarshal([]byte(`{"plan_type":"pro","rate_limit":{"allowed":true,"primary_window":{"used_percent":7,"limit_window_seconds":18000}},
		"additional_rate_limits":[{"metered_feature":"codex_bengalfox","limit_name":"GPT-5.3-Codex-Spark","rate_limit":{"primary_window":{"used_percent":3,"limit_window_seconds":18000}}}]}`), &usage); err != nil {
		t.Fatal(err)
	}
	windows := usage.displayWindows()
	if len(windows) != 2 || windows[0].Feature != "" || windows[0].UsedPercent != 7 || windows[1].Feature != "GPT-5.3-Codex-Spark" || windows[1].UsedPercent != 3 {
		t.Fatalf("windows = %+v, want the account's at 7%% and Spark's at 3%%", windows)
	}
}

// fetchCodexUsageBody runs FetchCodexUsageDetails -- the one entry point every
// sweep, `sr status` and reset path uses -- over a canned usage body.
func fetchCodexUsageBody(t *testing.T, body string) (CodexUsageDetails, error) {
	t.Helper()
	client := &http.Client{Transport: codexRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, body), nil
	})}
	return FetchCodexUsageDetails(context.Background(), client, Account{ID: "seat", Provider: ProviderCodex, AuthMode: AuthModeOAuth, Token: "test-token"})
}

// spend_control is decoded for every Codex seat, subscription seats included,
// and OpenAI already mixes string and number encodings inside it. A field that
// drifts there must never cost the rate_limit windows it sits beside.
func TestCodexUsageSpendControlDriftNeverSinksTheResponse(t *testing.T) {
	for _, spend := range []string{`"capped"`, `{"reached": "no", "individual_limit": {"used_percent": 90, "reset_at": "2026-10-01T00:00:00Z"}}`} {
		details, err := fetchCodexUsageBody(t, `{"plan_type": "business", "rate_limit": {"allowed": true, "limit_reached": false,
			"primary_window": {"used_percent": 20, "limit_window_seconds": 18000, "reset_after_seconds": 3600},
			"secondary_window": {"used_percent": 15, "limit_window_seconds": 604800, "reset_after_seconds": 600000}}, "spend_control": `+spend+`}`)
		if got := usedOf(details); err != nil || got != "primary 20, secondary 15" {
			t.Errorf("spend_control %s: %q, %v, want the rate_limit windows", spend, got, err)
		}
	}
}

// A usage-based seat (no included-usage window) whose spend_control arrives
// but yields no spend window must not be published as zero windows: those
// score Headroom 1.0 and Fresh. The fetch fails instead, so the seat reads
// unmeasured. individual_limit: null is a seat with no cap: zero windows is
// then the truth.
func TestCodexUsageUnreadableSpendControlLeavesTheSeatUnmeasured(t *testing.T) {
	const unread = "unreadable"
	for spend, want := range map[string]string{
		`"capped"`: unread,
		`{"reached": false, "individual_limit": {"used_percent": "NaN"}}`:           unread,
		`{"reached": false, "individual_limit": {"limit": "0", "used": "10"}}`:      unread,
		`{"reached": false, "individual_limit": {"used_percent": 40}}`:              "spend 40",
		`{"reached": false, "individual_limit": {"limit": "25000", "used": 10000}}`: "spend 40",
		`{"reached": true, "individual_limit": {"used_percent": "NaN"}}`:            "spend/reached 100",
		`{"reached": false, "individual_limit": null}`:                              "",
	} {
		details, err := fetchCodexUsageBody(t, `{"plan_type": "self_serve_business_usage_based", "rate_limit": null, "spend_control": `+spend+`}`)
		got := usedOf(details)
		if err != nil && strings.Contains(err.Error(), "spend_control") {
			got = unread
		} else if err != nil {
			t.Errorf("%s: %v", spend, err)
		}
		if got != want {
			t.Errorf("spend_control %s: %q, want %q", spend, got, want)
		}
	}
}

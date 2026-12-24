package accounts

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

type codexUsageTestTransport func(*http.Request) (*http.Response, error)

func (f codexUsageTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestFetchCodexUsageRejectsUnknownAccountQuota(t *testing.T) {
	for _, test := range []struct {
		name string
		body string
	}{
		{"missing rate limit", `{"plan_type":"pro"}`},
		{"empty rate limit", `{"plan_type":"pro","rate_limit":{}}`},
		{"null utilization", `{"rate_limit":{"primary_window":{"used_percent":null,"limit_window_seconds":18000}}}`},
		{"omitted utilization", `{"rate_limit":{"primary_window":{"limit_window_seconds":18000}}}`},
		{"negative utilization", `{"rate_limit":{"primary_window":{"used_percent":-1}}}`},
		{"over-100 utilization", `{"rate_limit":{"primary_window":{"used_percent":101}}}`},
		{"unknown weekly alongside known session", `{"rate_limit":{"primary_window":{"used_percent":20,"limit_window_seconds":18000},"secondary_window":{"used_percent":null,"limit_window_seconds":604800}}}`},
		{"model quota without account quota", `{"rate_limit":{},"additional_rate_limits":[{"limit_name":"model","rate_limit":{"primary_window":{"used_percent":0}}}]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &http.Client{Transport: codexUsageTestTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(test.body))}, nil
			})}
			details, err := FetchCodexUsageDetails(context.Background(), client, Account{AuthMode: AuthModeOAuth, Token: "test-token"})
			if err == nil || !strings.Contains(err.Error(), "quota is unknown") {
				t.Fatalf("unknown quota returned details %+v, error %v", details, err)
			}
		})
	}
}

func TestFetchCodexUsageKeepsExplicitZeroAndReached(t *testing.T) {
	for _, body := range []string{
		`{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000}}}`,
		`{"rate_limit":{"limit_reached":true,"primary_window":{"used_percent":null}}}`,
	} {
		client := &http.Client{Transport: codexUsageTestTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		details, err := FetchCodexUsageDetails(context.Background(), client, Account{AuthMode: AuthModeOAuth, Token: "test-token"})
		if err != nil || len(details.Windows) != 1 {
			t.Fatalf("known quota returned details %+v, error %v", details, err)
		}
		if strings.Contains(body, "limit_reached") {
			if details.Windows[0].Name != "reached" || details.Windows[0].UsedPercent != 100 {
				t.Fatalf("explicit exhaustion = %+v, want reached at 100%%", details.Windows)
			}
		} else if details.Windows[0].UsedPercent != 0 {
			t.Fatalf("explicit zero utilization = %+v", details.Windows)
		}
	}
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

func TestDisplayWindowsTagsAdditionalLimitsWithFeature(t *testing.T) {
	// Mirrors a real chatgpt usage response: an account-wide rate_limit plus one
	// additional rate limit whose machine name is a rotating codename
	// (codex_bengalfox) but whose limit_name is the model display name. The
	// Feature must be set from limit_name so routing keys off it rather than the
	// codename or a display-string substring.
	raw := `{
		"plan_type": "pro",
		"rate_limit": {
			"allowed": true,
			"primary_window": {"used_percent": 7, "limit_window_seconds": 18000, "reset_after_seconds": 3600},
			"secondary_window": {"used_percent": 2, "limit_window_seconds": 604800, "reset_after_seconds": 600000}
		},
		"additional_rate_limits": [
			{
				"metered_feature": "codex_bengalfox",
				"limit_name": "GPT-5.3-Codex-Spark",
				"rate_limit": {
					"primary_window": {"used_percent": 0, "limit_window_seconds": 18000, "reset_after_seconds": 3600}
				}
			}
		]
	}`
	var usage codexUsageResponse
	if err := json.Unmarshal([]byte(raw), &usage); err != nil {
		t.Fatal(err)
	}

	accountWide := 0
	featureWindows := 0
	for _, w := range usage.displayWindows() {
		if w.Feature == "" {
			accountWide++
			continue
		}
		if w.Feature != "GPT-5.3-Codex-Spark" {
			t.Fatalf("window %q has feature %q, want GPT-5.3-Codex-Spark", w.Name, w.Feature)
		}
		featureWindows++
	}
	if accountWide == 0 {
		t.Fatal("expected account-wide windows tagged with an empty Feature")
	}
	if featureWindows == 0 {
		t.Fatal("expected the additional rate limit window tagged with its limit_name as Feature")
	}
}

// withoutResetAt returns a copy of windows with ResetAt cleared. A rate_limit
// window's ResetAt is anchored to the fetch time (TestCodexWindowsCarryAbsoluteResetAt
// covers it), so comparisons about which windows a response yields drop it.
// Spend windows carry no ResetAt, and the tests that compare only those keep
// the exact comparison so that stays pinned.
func withoutResetAt(windows []UsageWindow) []UsageWindow {
	if windows == nil {
		return nil
	}
	out := append([]UsageWindow(nil), windows...)
	for i := range out {
		out[i].ResetAt = time.Time{}
	}
	return out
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
// and the upstream already mixes string and number encodings inside it. A
// field that drifts type there must never fail the response it sits in: on
// a subscription seat that would drop the rate_limit windows and leave the
// seat unmeasured, for a quota it does not even score. Before, each of these
// failed json.Unmarshal for the whole response.
func TestCodexUsageSpendControlDriftNeverSinksTheResponse(t *testing.T) {
	rateLimit := `"rate_limit": {"allowed": true, "limit_reached": false,
		"primary_window": {"used_percent": 20, "limit_window_seconds": 18000, "reset_after_seconds": 3600},
		"secondary_window": {"used_percent": 15, "limit_window_seconds": 604800, "reset_after_seconds": 600000}}`
	want := []UsageWindow{
		{Name: "primary", UsedPercent: 20, LimitWindowSeconds: 18000, ResetAfterSeconds: 3600},
		{Name: "secondary", UsedPercent: 15, LimitWindowSeconds: 604800, ResetAfterSeconds: 600000},
	}
	for name, spend := range map[string]string{
		"reset_at ISO string":        `{"reached": false, "individual_limit": {"used_percent": 90, "reset_at": "2026-10-01T00:00:00Z"}}`,
		"fractional reset_after":     `{"reached": false, "individual_limit": {"used_percent": 90, "reset_after_seconds": 2190075.5}}`,
		"string reset_after":         `{"reached": false, "individual_limit": {"used_percent": 90, "reset_after_seconds": "2190075"}}`,
		"reached as a word":          `{"reached": "no", "individual_limit": {"used_percent": 90}}`,
		"reached as a string bool":   `{"reached": "false", "individual_limit": {"used_percent": 90}}`,
		"source an object":           `{"reached": false, "individual_limit": {"source": {"kind": "workspace"}, "used_percent": 90}}`,
		"individual_limit a string":  `{"reached": false, "individual_limit": "25000"}`,
		"spend_control a string":     `"capped"`,
		"spend_control an array":     `[1, 2]`,
		"individual_limit an array":  `{"reached": true, "individual_limit": [90]}`,
		"reached an object":          `{"reached": {"value": true}, "individual_limit": {"used_percent": 90}}`,
		"remaining_percent a string": `{"reached": false, "individual_limit": {"used_percent": 90, "remaining_percent": "ten"}}`,
	} {
		raw := `{"plan_type": "business", ` + rateLimit + `, "spend_control": ` + spend + `}`
		var usage codexUsageResponse
		if err := json.Unmarshal([]byte(raw), &usage); err != nil {
			t.Fatalf("%s: a drifted spend_control failed the whole response: %v", name, err)
		}
		if got := withoutResetAt(usage.windows()); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: windows() = %+v, want the rate_limit windows %+v", name, got, want)
		}
		details, err := fetchCodexUsageBody(t, raw)
		if err != nil {
			t.Fatalf("%s: FetchCodexUsageDetails failed a subscription seat on its spend_control: %v", name, err)
		}
		if got := withoutResetAt(details.Windows); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: fetched windows = %+v, want %+v", name, got, want)
		}
	}
}

// A usage-based seat (no included-usage window) whose spend_control arrives
// but yields no spend window must not be published as zero windows: those
// score Headroom 1.0 and Fresh, the phantom this parser exists to remove. The
// fetch fails instead, so the seat reads unmeasured and the error is shown
// and logged. Before, each of these fetched cleanly with no windows.
func TestCodexUsageUnreadableSpendControlLeavesTheSeatUnmeasured(t *testing.T) {
	for name, spend := range map[string]string{
		"used_percent NaN":             `{"reached": false, "individual_limit": {"used_percent": "NaN"}}`,
		"every amount null":            `{"reached": false, "individual_limit": {"used_percent": null, "limit": null, "used": null}}`,
		"zero limit, no percentage":    `{"reached": false, "individual_limit": {"limit": "0", "used": "10"}}`,
		"empty individual_limit":       `{"reached": false, "individual_limit": {}}`,
		"individual_limit a string":    `{"reached": false, "individual_limit": "25000"}`,
		"spend_control a string":       `"capped"`,
		"reached an object, no amount": `{"reached": {"value": true}, "individual_limit": {"used_percent": "unknown"}}`,
	} {
		raw := `{"plan_type": "self_serve_business_usage_based", "rate_limit": null, "spend_control": ` + spend + `}`
		details, err := fetchCodexUsageBody(t, raw)
		if err == nil {
			t.Fatalf("%s: fetched cleanly with windows %+v; an unreadable cap must leave the seat unmeasured, not full", name, details.Windows)
		}
		if !strings.Contains(err.Error(), "spend_control") {
			t.Fatalf("%s: err = %v, want it to name spend_control", name, err)
		}
	}

	// What still fetches cleanly. A readable percentage, obviously. reached on
	// its own is authoritative. And individual_limit: null is what a seat with
	// no per-member cap would send: zero windows is then the truth, not a gap.
	for name, tc := range map[string]struct {
		spend string
		want  []UsageWindow
	}{
		"readable":                     {`{"reached": false, "individual_limit": {"used_percent": 40}}`, []UsageWindow{{Name: "spend", UsedPercent: 40, LimitWindowSeconds: 30 * 24 * 3600}}},
		"reached, amounts unreadable":  {`{"reached": true, "individual_limit": {"used_percent": "NaN"}}`, []UsageWindow{{Name: "spend/reached", UsedPercent: 100}}},
		"reached, no individual_limit": {`{"reached": true, "individual_limit": null}`, []UsageWindow{{Name: "spend/reached", UsedPercent: 100}}},
		"no individual cap":            {`{"reached": false, "individual_limit": null}`, nil},
	} {
		raw := `{"plan_type": "self_serve_business_usage_based", "rate_limit": null, "spend_control": ` + tc.spend + `}`
		details, err := fetchCodexUsageBody(t, raw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !reflect.DeepEqual(details.Windows, tc.want) {
			t.Fatalf("%s: windows = %+v, want %+v", name, details.Windows, tc.want)
		}
	}

	// A null spend_control is not an unreadable one, but with rate_limit null
	// too the seat reported no quota at all. Zero windows would score it
	// Headroom 1.0 and Fresh, so the fetch fails as an unknown quota (upstream
	// #497), never with the spend_control message.
	_, err := fetchCodexUsageBody(t, `{"plan_type": "self_serve_business_usage_based", "rate_limit": null, "spend_control": null}`)
	if err == nil || !strings.Contains(err.Error(), "quota is unknown") || strings.Contains(err.Error(), "spend_control") {
		t.Fatalf("spend_control null with rate_limit null: err = %v, want the unknown-quota error", err)
	}
}

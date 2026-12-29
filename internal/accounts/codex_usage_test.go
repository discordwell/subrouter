package accounts

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// usedOf is what OpenAI's usage page says when it answers body: each window's name and percent, with the model that it is for.
func usedOf(t *testing.T, body string) (string, error) {
	t.Helper()
	client := &http.Client{Transport: codexRoundTripFunc(func(*http.Request) (*http.Response, error) { return jsonResponse(http.StatusOK, body), nil })}
	details, err := FetchCodexUsageDetails(context.Background(), client, Account{ID: "seat", Provider: ProviderCodex, AuthMode: AuthModeOAuth, Token: "test-token"})
	var said []string
	for _, w := range details.Windows {
		said = append(said, strings.TrimSpace(fmt.Sprint(w.Name, " ", w.UsedPercent, " ", w.Feature)))
	}
	return strings.Join(said, ", "), err
}

// A quota that OpenAI did not say is not an empty one: that account would get every new chat. And one odd field costs no other.
func TestWhatOpenAISaysOfAQuota(t *testing.T) {
	const unknown = "unknown"
	limits := func(more string) string {
		return `{"rate_limit":{"primary_window":{"used_percent":20,"limit_window_seconds":18000},"secondary_window":{"used_percent":15,"limit_window_seconds":604800}},` + more + `}`
	}
	seat := func(spend string) string { // it pays by use and has no plan's limits (PATCHES §42)
		return `{"plan_type":"self_serve_business_usage_based","rate_limit":null,"spend_control":` + spend + `}`
	}
	for body, want := range map[string]string{
		`{"plan_type":"pro"}`:                 unknown,
		`{"plan_type":"pro","rate_limit":{}}`: unknown,
		`{"rate_limit":{"primary_window":{"used_percent":null,"limit_window_seconds":18000}}}`:                                                                      unknown,
		`{"rate_limit":{"primary_window":{"limit_window_seconds":18000}}}`:                                                                                          unknown,
		`{"rate_limit":{"primary_window":{"used_percent":-1}}}`:                                                                                                     unknown,
		`{"rate_limit":{"primary_window":{"used_percent":101}}}`:                                                                                                    unknown,
		`{"rate_limit":{"primary_window":{"used_percent":20,"limit_window_seconds":18000},"secondary_window":{"used_percent":null,"limit_window_seconds":604800}}}`: unknown,
		`{"rate_limit":{},"additional_rate_limits":[{"limit_name":"model","rate_limit":{"primary_window":{"used_percent":0}}}]}`:                                    unknown,
		`{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000}}}`:                                                                         "primary 0",
		`{"rate_limit":{"limit_reached":true,"primary_window":{"used_percent":null}}}`:                                                                              "reached 100",
		limits(`"spend_control":"capped"`):                                                                                                                          "primary 20, secondary 15",
		limits(`"spend_control":{"reached":"no","individual_limit":{"used_percent":90,"reset_at":"2026-10-01T00:00:00Z"}}`):                                         "primary 20, secondary 15",
		limits(`"additional_rate_limits":[{"limit_name":"model","rate_limit":{"primary_window":{"used_percent":null}}}]`):                                           "primary 20, secondary 15",
		// A model's limit goes by the model's name. metered_feature is a codename that changes.
		limits(`"additional_rate_limits":[{"metered_feature":"codex_bengalfox","limit_name":"GPT-5.3-Codex-Spark","rate_limit":{"primary_window":{"used_percent":3,"limit_window_seconds":18000}}}]`): "primary 20, secondary 15, GPT-5.3-Codex-Spark/primary 3 GPT-5.3-Codex-Spark",
		seat(`"capped"`): unknown,
		seat(`{"reached":false,"individual_limit":{"used_percent":"NaN"}}`):         unknown,
		seat(`{"reached":false,"individual_limit":{"limit":"0","used":"10"}}`):      unknown,
		seat(`{"reached":false,"individual_limit":{"used_percent":40}}`):            "spend 40",
		seat(`{"reached":false,"individual_limit":{"limit":"25000","used":10000}}`): "spend 40",
		seat(`{"reached":true,"individual_limit":{"used_percent":"NaN"}}`):          "spend/reached 100",
		seat(`{"reached":false,"individual_limit":null}`):                           "", // no cap, so nothing to measure
	} {
		got, err := usedOf(t, body)
		if err != nil {
			got = unknown
		}
		if got != want {
			t.Errorf("%s\nis read as %q (%v), want %q", body, got, err, want)
		}
	}
}

// Whether a week is spent, and how long until it comes back, by the one rule of `sr status`, the daemon and a claim. An hour that
// has passed counts for nothing: a page may be older than the roll.
func TestWhenAWeekIsSpent(t *testing.T) {
	const week, fiveHours, month = 7 * 24 * 3600, 5 * 3600, 30 * 24 * 3600
	window := func(name string, used float64, length int64) UsageWindow {
		return UsageWindow{Name: name, UsedPercent: used, LimitWindowSeconds: length, ResetAfterSeconds: length / 2}
	}
	rolled := func(w UsageWindow) UsageWindow { w.ResetAt = time.Now().Add(-time.Minute); return w }
	model := window("spark/primary", 100, week)
	model.Feature = "spark"
	reached := window("reached", 100, 0) // limit_reached, which names no window and no time
	for name, c := range map[string]struct {
		windows []UsageWindow
		spent   bool
		wait    int64
	}{
		"in the first slot":                       {[]UsageWindow{window("primary", 100, week)}, true, week / 2},
		"in the second":                           {[]UsageWindow{window("primary", 10, fiveHours), window("secondary", 100, week)}, true, week / 2},
		"an old page that names no length":        {[]UsageWindow{window("secondary", 100, 0)}, true, 0},
		"Claude's":                                {[]UsageWindow{window("7d", 100, 0)}, true, 0},
		"a model's week":                          {[]UsageWindow{window("primary", 20, week), model}, false, 0},
		"a limit is reached, and no week named":   {[]UsageWindow{window("primary", 60, fiveHours), reached}, true, 0},
		"it is the five hours, beside a week":     {[]UsageWindow{window("primary", 100, fiveHours), window("secondary", 40, week), reached}, false, 0},
		"it is the five hours, and no week named": {[]UsageWindow{window("primary", 100, fiveHours), reached}, false, 0},
		"the five hours alone":                    {[]UsageWindow{window("primary", 100, fiveHours)}, false, 0},
		"a seat's cap":                            {[]UsageWindow{window(CodexSpendWindowName, 100, month)}, true, month / 2},
		"a seat's cap with room":                  {[]UsageWindow{window(CodexSpendWindowName, 60, month)}, false, 0},
		"a seat's cap reached before 100%":        {[]UsageWindow{window(CodexSpendWindowName, 95, month), window(CodexSpendReachedWindowName, 100, 0)}, true, 0},
		"it has rolled":                           {[]UsageWindow{rolled(window("secondary", 100, week)), reached}, false, 0},
		"the five hours have rolled":              {[]UsageWindow{rolled(window("primary", 100, fiveHours)), reached}, false, 0},
	} {
		if _, spent := WeeklyCookedWindow(c.windows); spent != c.spent || WeeklyResetWait(c.windows) != c.wait {
			t.Errorf("%s: spent %v for %d s, want %v for %d", name, spent, WeeklyResetWait(c.windows), c.spent, c.wait)
		}
	}
}

// A page that is some minutes old counts down to the hour that the provider named. A week that nobody has begun stays whole: the
// board and whoever sends the turn that starts a week see it by that.
func TestAPageCountsDownToTheHourOfItsRoll(t *testing.T) {
	const week = 7 * 24 * 3600
	at := time.Date(2026, 9, 28, 3, 19, 0, 0, time.UTC)
	page := []UsageWindow{{ResetAfterSeconds: 9999, ResetAt: at}, {ResetAfterSeconds: week, LimitWindowSeconds: week, ResetAt: at}}
	for left, want := range map[time.Duration]int64{2 * time.Minute: 120, -time.Minute: 0} {
		if got := ResetsAsOf(page, at.Add(-left)); got[0].ResetAfterSeconds != want || got[1].ResetAfterSeconds != week || page[0].ResetAfterSeconds != 9999 {
			t.Errorf("%s before it %d s are left, and %d of a week that has not begun; want %d and all", left, got[0].ResetAfterSeconds, got[1].ResetAfterSeconds, want)
		}
	}
}

// One date that can't be written emptied the usage page for every account.
func TestAnOddDateCostsNoOtherRow(t *testing.T) {
	good := time.Unix(1790812800, 0)
	body, err := json.Marshal([]UsageWindow{{Name: "5h", UsedPercent: 10, ResetAt: time.Unix(1790812800000, 0)}, {Name: "7d", UsedPercent: 20, ResetAt: good}})
	var read []UsageWindow
	if err != nil || json.Unmarshal(body, &read) != nil || len(read) != 2 {
		t.Fatalf("written as %s (%v)", body, err)
	}
	if read[0].UsedPercent != 10 || !read[0].ResetAt.IsZero() || !read[1].ResetAt.Equal(good) {
		t.Errorf("read back as %+v, want the odd date gone and nothing else", read)
	}
}

// Each kind of saved reset as Anthropic and OpenAI have sent it. What a claim gives back goes by the kind, and one that nobody
// knows is claimed by hand alone.
func TestWhatKindASavedResetIs(t *testing.T) {
	claude := func(clears ...string) ResetReading { return ResetReading{Provider: ProviderClaude, Clears: clears} }
	for want, readings := range map[ResetKind][]ResetReading{
		ResetKindClaudeWeek:      {claude("seven_day", "seven_day_overage_included"), claude("five_hour", "seven_day", "seven_day_overage_included"), claude()},
		ResetKindClaudeFable:     {claude("seven_day_overage_included"), claude("five_hour", "seven_day_overage_included")},
		ResetKindCodexRateLimits: {{Provider: ProviderCodex, Type: "codex_rate_limits"}, {Provider: ProviderCodex, Source: CodexResetCountSource}},
		ResetKindUnknown: {claude("five_hour"), claude("seven_day_opus"), {Provider: ProviderClaude, Type: "codex_rate_limits", Clears: []string{"five_hour"}},
			{Provider: ProviderCodex, Type: "codex_spark_limits"}, {Provider: ProviderCodex}, {Provider: ProviderCodex, Source: "complimentary_reset"}},
	} {
		for _, reading := range readings {
			got := ResetKindUnknown
			if spec, ok := ClassifyReset(reading); ok {
				got = spec.Kind
			}
			if got != want {
				t.Errorf("%+v is of the kind %q, want %q", reading, got, want)
			}
		}
	}
}

// OpenAI answers its own client alone. The credit that ends first is used first, or it lapses, and an answer that names no credit
// is a claim that worked (PATCHES §170).
func TestACodexCreditIsUsedAsCodexDoes(t *testing.T) {
	in := func(days int) string { return time.Now().AddDate(0, 0, days).UTC().Format(time.RFC3339) }
	credits := fmt.Sprintf(`{"credits":[{"id":"no-end","status":"available"},{"id":"late","status":"available","expires_at":%q},{"id":"used","status":"redeemed","expires_at":%q},
		{"id":"lapsed","status":"available","expires_at":%q},{"id":"soon","status":"available","expires_at":%q}]}`, in(24), in(2), in(-1), in(5))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-123" || r.Header.Get("User-Agent") != codexCLIUserAgent || r.Header.Get("ChatGPT-Account-ID") != "acct-1" {
			t.Errorf("OpenAI was asked with %v", r.Header)
		}
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, credits)
			return
		}
		var asked map[string]string
		if _ = json.NewDecoder(r.Body).Decode(&asked); r.URL.Path != "/credits/consume" || r.Header.Get("Content-Type") != "application/json" || asked["credit_id"] != "soon" || asked["redeem_request_id"] != "req-7" {
			t.Errorf("%s got %v", r.URL.Path, asked)
		}
		_, _ = io.WriteString(w, `{"code":"reset","windows_reset":1}`)
	}))
	defer server.Close()
	previous := codexRateLimitResetCreditsURL
	codexRateLimitResetCreditsURL = server.URL + "/credits"
	defer func() { codexRateLimitResetCreditsURL = previous }()
	account := Account{Provider: ProviderCodex, AuthMode: AuthModeOAuth, Email: "user@example.com", Token: "tok-123", AccountID: "acct-1"}
	listed, err := ListRateLimitResetCredits(context.Background(), server.Client(), account)
	credit, found := FirstAvailableRateLimitResetCredit(listed, time.Now())
	if err != nil || !found || credit.ID != "soon" {
		t.Fatalf("the credit to use is %+v (%v, %v), want the one that ends first", credit, found, err)
	}
	if used, err := ConsumeRateLimitResetCredit(context.Background(), server.Client(), account, credit, "req-7"); err != nil || used.ID != "soon" || used.Status != "redeemed" {
		t.Errorf("after the claim it is %+v (%v)", used, err)
	}
}

package accounts

import (
	"testing"
	"time"
)

// Each kind the providers have shown is one table entry, and a reading no
// entry recognizes is unknown (PATCHES §91.1). Claude's kinds are read from
// what a grant clears (§64); a Codex credit's from its reset_type, and the
// usage reading's bare count from the key it came under.
func TestTheResetKindsTableNamesEveryKnownKind(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reading ResetReading
		want    ResetKind
	}{
		{"december's week reset", ResetReading{Provider: ProviderClaude, Clears: []string{"seven_day", "seven_day_overage_included"}}, ResetKindClaudeWeek},
		{"october's week reset", ResetReading{Provider: ProviderClaude, Clears: []string{"five_hour", "seven_day", "seven_day_overage_included"}}, ResetKindClaudeWeek},
		{"a grant that lists nothing", ResetReading{Provider: ProviderClaude}, ResetKindClaudeWeek},
		{"a Fable reset", ResetReading{Provider: ProviderClaude, Clears: []string{"seven_day_overage_included"}}, ResetKindClaudeFable},
		{"a Fable reset that also clears five_hour", ResetReading{Provider: ProviderClaude, Clears: []string{"five_hour", "seven_day_overage_included"}}, ResetKindClaudeFable},
		{"a Claude grant that clears five_hour alone", ResetReading{Provider: ProviderClaude, Clears: []string{"five_hour"}}, ResetKindUnknown},
		{"a Codex credit", ResetReading{Provider: ProviderCodex, Type: "codex_rate_limits"}, ResetKindCodexRateLimits},
		{"a Codex count before its list", ResetReading{Provider: ProviderCodex, Source: CodexResetCountSource}, ResetKindCodexRateLimits},
		{"a Codex credit of another type", ResetReading{Provider: ProviderCodex, Type: "codex_spark_limits"}, ResetKindUnknown},
		{"a Codex credit with no type", ResetReading{Provider: ProviderCodex}, ResetKindUnknown},
		{"a Codex count under another key", ResetReading{Provider: ProviderCodex, Source: "complimentary_reset"}, ResetKindUnknown},
		{"a Codex type on a Claude reading", ResetReading{Provider: ProviderClaude, Type: "codex_rate_limits", Clears: []string{"five_hour"}}, ResetKindUnknown},
	} {
		got := ResetKindUnknown
		if spec, ok := ClassifyReset(tc.reading); ok {
			got = spec.Kind
		}
		if got != tc.want {
			t.Errorf("%s: kind %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A credit the account still holds is one not redeemed and not past its
// expiry; a credit that states no expiry is held.
func TestCreditHeldAt(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		credit RateLimitResetCredit
		want   bool
	}{
		{RateLimitResetCredit{Status: "available", ExpiresAt: "2026-12-01T00:00:00Z"}, true},
		{RateLimitResetCredit{ExpiresAt: "2026-12-01T00:00:00Z"}, true},
		{RateLimitResetCredit{Status: "available"}, true},
		{RateLimitResetCredit{Status: "redeemed", ExpiresAt: "2026-12-01T00:00:00Z"}, false},
		{RateLimitResetCredit{Status: "available", ExpiresAt: "2026-11-23T12:00:00Z"}, false},
		{RateLimitResetCredit{Status: "available", ExpiresAt: "2026-11-20T00:00:00Z"}, false},
	} {
		if got := CreditHeldAt(tc.credit, now); got != tc.want {
			t.Errorf("%+v: held %v, want %v", tc.credit, got, tc.want)
		}
	}
}

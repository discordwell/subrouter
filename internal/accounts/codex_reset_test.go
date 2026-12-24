package accounts

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// useResetTestServer points the reset-credit package vars at srv for the
// duration of the test and returns a restore func. Every test that exercises
// the live reset endpoints calls this so the production chatgpt.com URL is
// never hit.
func useResetTestServer(t *testing.T, srv *httptest.Server) {
	t.Helper()
	orig := codexRateLimitResetCreditsURL
	codexRateLimitResetCreditsURL = srv.URL + "/wham/rate-limit-reset-credits"
	t.Cleanup(func() { codexRateLimitResetCreditsURL = orig })
}

func oauthAccountForTest() Account {
	return Account{
		Provider:  ProviderCodex,
		AuthMode:  AuthModeOAuth,
		Email:     "user@example.com",
		Token:     "tok-123",
		AccountID: "acct-1",
	}
}

// OpenAI answers its own client only.
func TestListRateLimitResetCredits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-123" || r.Header.Get("User-Agent") != codexCLIUserAgent {
			t.Errorf("the list was asked for with %v", r.Header)
		}
		_, _ = w.Write([]byte(`{"credits":[{"id":"RateLimitResetCredit_abc","reset_type":"codex_rate_limits","status":"available"}]}`))
	}))
	defer srv.Close()
	useResetTestServer(t, srv)
	credits, err := ListRateLimitResetCredits(context.Background(), srv.Client(), oauthAccountForTest())
	if err != nil || len(credits) != 1 || credits[0].ID != "RateLimitResetCredit_abc" || credits[0].Status != "available" {
		t.Fatalf("credits %+v, %v", credits, err)
	}
}

func TestConsumeRateLimitResetCredit(t *testing.T) {
	var gotMethod, gotContentType string
	var gotBody map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotContentType = r.Header.Get("Content-Type")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":"reset","credit":{"id":"RateLimitResetCredit_abc","status":"redeemed"}}`))
	}))
	defer srv.Close()
	useResetTestServer(t, srv)

	credit, err := ConsumeRateLimitResetCredit(context.Background(), srv.Client(),
		oauthAccountForTest(), RateLimitResetCredit{ID: "RateLimitResetCredit_abc"}, "req-7")
	if err != nil {
		t.Fatalf("Consume: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", gotMethod)
	}
	if gotContentType != "application/json" {
		t.Errorf("Content-Type = %q", gotContentType)
	}
	if gotBody["credit_id"] != "RateLimitResetCredit_abc" {
		t.Errorf("credit_id = %q", gotBody["credit_id"])
	}
	if gotBody["redeem_request_id"] != "req-7" {
		t.Errorf("redeem_request_id = %q", gotBody["redeem_request_id"])
	}
	if credit.Status != "redeemed" {
		t.Errorf("credit status = %q, want redeemed", credit.Status)
	}
}

// Redeeming must burn the credit that lapses first: an account holding an
// October 3 and an October 22 credit that spends the later one loses the
// earlier one for nothing.
func TestFirstAvailableRateLimitResetCreditPicksSoonestExpiry(t *testing.T) {
	at := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339) }
	body := fmt.Sprintf(`{"credits":[
		{"id":"no-expiry","status":"available"},
		{"id":"late","status":"available","expires_at":%q},
		{"id":"redeemed-soon","status":"redeemed","expires_at":%q},
		{"id":"expired-available","status":"available","expires_at":%q},
		{"id":"soon","status":"available","expires_at":%q}
	]}`, at(24*24*time.Hour), at(2*24*time.Hour), at(-time.Hour), at(5*24*time.Hour))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	useResetTestServer(t, srv)

	credit, ok, err := FirstAvailableRateLimitResetCredit(context.Background(), srv.Client(), oauthAccountForTest())
	if err != nil || !ok {
		t.Fatalf("FirstAvailable: ok=%v err=%v", ok, err)
	}
	if credit.ID != "soon" {
		t.Errorf("got %q, want the soonest-expiring unexpired available credit", credit.ID)
	}
}

// OpenAI may answer a claim without naming the credit (PATCHES §170), as
// Codex's own client reads it.
func TestAClaimWhoseAnswerNamesNoCreditCounts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/consume") {
			_, _ = w.Write([]byte(`{"code":"reset","windows_reset":1}`))
			return
		}
		_, _ = w.Write([]byte(`{"credits":[{"id":"RateLimitResetCredit_abc","status":"available"}]}`))
	}))
	defer srv.Close()
	useResetTestServer(t, srv)
	credit, err := RedeemRateLimitReset(context.Background(), srv.Client(), oauthAccountForTest())
	if err != nil || credit.ID != "RateLimitResetCredit_abc" || credit.Status != "redeemed" {
		t.Fatalf("the credit redeemed is %+v, %v", credit, err)
	}
}

func TestRateLimitResetRejectsAPIKeyAndEmptyToken(t *testing.T) {
	if _, err := ListRateLimitResetCredits(context.Background(), nil, Account{AuthMode: AuthModeAPIKey}); err == nil {
		t.Error("expected error for API-key account")
	}
	if _, err := ListRateLimitResetCredits(context.Background(), nil, Account{AuthMode: AuthModeOAuth, Token: ""}); err == nil {
		t.Error("expected error for empty token")
	}
}

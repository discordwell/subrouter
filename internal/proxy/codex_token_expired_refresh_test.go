package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// codexTokenExpiredBody is what OpenAI said on 2026-11-16 of a login whose plan had changed, eight days before it was to end.
// One renewal brought it back.
const codexTokenExpiredBody = `{"error":{"message":"Your authentication token has expired. Please try refreshing it.","type":"invalid_request_error","code":"token_expired","param":null},"status":401,"detail":{"code":"token_expired","message":"Your authentication token has expired. Please try refreshing it."}}`

const codexRenewedProUsageBody = `{"plan_type":"pro","rate_limit":{"allowed":true,"limit_reached":false,
	"primary_window":{"used_percent":10,"limit_window_seconds":18000,"reset_after_seconds":3600},
	"secondary_window":{"used_percent":20,"limit_window_seconds":604800,"reset_after_seconds":300000}}}`

// The daemon reads the limits for its choice and for the page, two readings that do not know of each other. When both meet a
// login that OpenAI has ended early, it is renewed once, since its refresh token is good for one time, and both have the
// answer of the new one.
func TestTwoReadingsRenewALoginOnce(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		const email = "owner@example.com"
		old, renewed := proxyStoredOAuthAccount(email, "old", time.Now().Add(8*24*time.Hour)), proxyStoredOAuthAccount(email, "new", time.Now().Add(10*24*time.Hour)).Auth.Tokens
		var renewals atomic.Int32
		openAI := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			time.Sleep(100 * time.Millisecond)
			switch by := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); {
			case r.URL.Host == "auth.openai.com":
				renewals.Add(1)
				body, _ := json.Marshal(map[string]string{"access_token": renewed.AccessToken, "refresh_token": renewed.RefreshToken, "id_token": renewed.IDToken})
				return paidAnswer(200, "application/json", body), nil
			case by == renewed.AccessToken:
				return paidAnswer(200, "application/json", []byte(codexRenewedProUsageBody)), nil
			}
			return paidAnswer(401, "application/json", []byte(codexTokenExpiredBody)), nil
		})
		store := accounts.CodexStore{Dir: t.TempDir(), DisableActiveAuthSync: true, RequireIsolatedOAuth: true}
		if err := store.SaveStored(old); err != nil {
			t.Fatal(err)
		}
		pool := storedPoolAccounts(t, store)
		server := Server{AccountRef: NewAccountRef(store, pool, &http.Client{Transport: openAI}), SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))}
		scores := make(chan []selectacct.Score, 1)
		go func() {
			read, _ := server.scoreAccounts(context.Background(), pool)
			scores <- read
		}()
		page := httptest.NewRecorder()
		server.handleUsageStatus(page, httptest.NewRequest(http.MethodGet, "/_subrouter/usage-status", nil))
		var rows []AccountUsageStatus
		if err := json.Unmarshal(page.Body.Bytes(), &rows); err != nil || len(rows) != 1 || rows[0].Error != "" || !rows[0].Refreshed || rows[0].PlanType != "pro" {
			t.Errorf("the page says %s", page.Body)
		}
		if score, ok := selectacct.NewScheduler(<-scores).LookupScore(accounts.ProviderCodex, email); !ok || !score.Fresh || score.Headroom < 0.79 || score.Headroom > 0.81 {
			t.Errorf("the choice goes by %+v, want 80%% left", score)
		}
		if n, turnsGoBy := renewals.Load(), server.AccountRef.All()[0].Token; n != 1 || turnsGoBy != renewed.AccessToken {
			t.Errorf("OpenAI was sent the refresh token %d times, and turns go out with the new login: %v", n, turnsGoBy == renewed.AccessToken)
		}
	})
}

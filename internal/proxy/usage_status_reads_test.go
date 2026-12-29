package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/providers"
	"github.com/discordwell/subrouter/selectacct"
)

// clockUsageTransport answers the sweep's usage GET with windows whose resets
// are relative to the CURRENT clock -- inside a synctest bubble that is the
// fake clock.
type clockUsageTransport struct{}

func (clockUsageTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	body := fmt.Sprintf(`{"five_hour":{"utilization":10.0,"resets_at":%q},"seven_day":{"utilization":5.0,"resets_at":%q}}`,
		now.Add(2*time.Hour).Format(time.RFC3339), now.Add(72*time.Hour).Format(time.RFC3339))
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
}

// The providers limit how often their usage pages may be read. However often somebody
// looks at this machine's page, and the status line of an open window looks every 30 s, each
// login is asked once in usageWindowsTTL by the page and the scoring together, and a key once
// in usageStatusCacheTTL. On 2026-12-28 a Codex login was asked 25 times in ten minutes. What
// the answer says beside the meters reaches the page whoever asked.
func TestFrequentUsageStatusReadsDoNotMultiplyUpstreamUsageFetches(t *testing.T) {
	const turnEvery, span = 2 * time.Second, 10 * time.Minute
	for _, readEvery := range []time.Duration{0, 10 * time.Second, 40 * time.Second} {
		t.Run(fmt.Sprintf("read every %s", readEvery), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				asked := &askedByHost{}
				ref := cacheTestAccountRef(t, asked)
				if err := ref.store.SaveStored(proxyStoredOAuthAccount("codex@example.com", "live", time.Now().Add(240*time.Hour))); err != nil {
					t.Fatal(err)
				}
				if _, _, err := ref.store.AddAPIKeyForProvider("key", "secret", accounts.ProviderOpenRouter); err != nil {
					t.Fatal(err)
				}
				ref.providerUpstreams = providers.Set{"openrouter": mustParseURL(t, "https://openrouter.test/api/v1")}
				loaded, err := loadAccountRefAccounts(ref.store, ref.claudeStore, nil)
				if err != nil {
					t.Fatal(err)
				}
				ref.accounts = loaded
				server := Server{AccountRef: ref, SchedulerRef: selectacct.NewSchedulerRef(selectacct.Scheduler{}), UsageScoreTTL: 30 * time.Second}

				var page []AccountUsageStatus
				for at := time.Duration(0); at < span; at += turnEvery {
					server.refreshUsageScoresIfStale(t.Context())
					if readEvery > 0 && at%readEvery == 0 {
						rec := httptest.NewRecorder()
						server.handleUsageStatus(rec, httptest.NewRequest(http.MethodGet, "/_subrouter/usage-status", nil))
						if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
							t.Fatal(err)
						}
					}
					time.Sleep(turnEvery)
				}

				logins := int(span / usageWindowsTTL)
				for _, host := range []string{"api.anthropic.com/api/oauth/usage", "chatgpt.com/backend-api/wham/usage"} {
					if n := asked.count(host); n < logins-1 || n > logins+1 {
						t.Errorf("%s was asked %d times in %s, want about %d", host, n, span, logins)
					}
				}
				keys := 0
				if readEvery > 0 {
					keys = int(span/max(readEvery, usageStatusCacheTTL)) + 1
				}
				if n := asked.count("openrouter.test/api/v1/key"); n > keys || readEvery > 0 && n == 0 {
					t.Errorf("the key was asked for %d times in %s, want at most %d", n, span, keys)
				}
				for _, row := range page {
					if row.ID == "codex@example.com" && (row.Credits == nil || row.Credits.Balance != fmt.Sprint(asked.count("chatgpt.com/backend-api/wham/usage")) ||
						row.PlanType != "plus" || row.ComplimentaryReset == nil || *row.ComplimentaryReset.Remaining != 3) {
						t.Errorf("the page lacks the credits, the plan or the resets of the last answer: %+v", row)
					}
				}
				if readEvery > 0 && len(page) != 3 {
					t.Errorf("%d rows on the page, want 3", len(page))
				}
			})
		})
	}
}

// askedByHost answers each usage page with figures of the moment and counts its requests. The
// balance on OpenAI's page is the number of the request.
type askedByHost struct {
	mu sync.Mutex
	n  map[string]int
}

func (a *askedByHost) count(page string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.n[page]
}

func (a *askedByHost) RoundTrip(req *http.Request) (*http.Response, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.n == nil {
		a.n = map[string]int{}
	}
	page := req.URL.Host + req.URL.Path
	a.n[page]++
	if page != "chatgpt.com/backend-api/wham/usage" {
		return clockUsageTransport{}.RoundTrip(req)
	}
	body := fmt.Sprintf(`{"plan_type":"plus","credits":{"has_credits":true,"balance":"%d"},"rate_limit_reset_credits":{"available_count":3},
		"rate_limit":{"allowed":true,"primary_window":{"used_percent":10,"limit_window_seconds":604800,"reset_after_seconds":300000,"reset_at":%d}}}`,
		a.n[page], time.Now().Add(300000*time.Second).Unix())
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: req}, nil
}

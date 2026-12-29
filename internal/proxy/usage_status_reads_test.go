package proxy

import (
	"context"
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

// Ten minutes of a busy daemon on a clock of its own. Every other second a turn comes whose client leaves at once, and in the first
// half somebody looks at the usage every second too, a page, a script or another box. The providers limit how often their pages may be
// read, and a burst of refusals once left healthy accounts with no score. So:
//   - a login is asked about once in the life of a reading, for the page and for the scores together, and a key only when somebody
//     looks. On 2026-12-28 a Codex login was asked 25 times in ten minutes;
//   - what the answer says beside the meters reaches the page, whoever asked;
//   - the scores stay as fresh as that. They once waited for the next one when the client left who had started them;
//   - a week rolls when the reading said, and not later by the reading's age, which passed for a new week (PATCHES §92.1).
func TestTheUsagePageIsAskedOnceForAllWhoLook(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const span, claude, codex, key = 10 * time.Minute, "api.anthropic.com/api/oauth/usage", "chatgpt.com/backend-api/wham/usage", "openrouter.test/api/v1/key"
		roll := time.Now().Add(72 * time.Hour).Truncate(time.Second)
		var mu sync.Mutex
		asked := map[string][]time.Time{}
		ref := cacheTestAccountRef(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if err := r.Context().Err(); err != nil {
				return nil, err
			}
			mu.Lock()
			page := r.URL.Host + r.URL.Path
			asked[page] = append(asked[page], time.Now())
			n := len(asked[page])
			mu.Unlock()
			time.Sleep(1500 * time.Millisecond)
			body := fmt.Sprintf(`{"five_hour":{"utilization":10.0,"resets_at":%q},"seven_day":{"utilization":5.0,"resets_at":%q}}`,
				time.Now().UTC().Add(2*time.Hour).Format(time.RFC3339), roll.UTC().Format(time.RFC3339))
			if page == codex {
				body = fmt.Sprintf(`{"plan_type":"plus","credits":{"has_credits":true,"balance":"%d"},"rate_limit_reset_credits":{"available_count":3},"rate_limit":
					{"allowed":true,"primary_window":{"used_percent":10,"limit_window_seconds":604800,"reset_after_seconds":%d,"reset_at":%d}}}`,
					n, int(time.Until(roll).Seconds()), roll.Unix())
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
		}))
		if err := ref.store.SaveStored(proxyStoredOAuthAccount("codex@example.com", "live", time.Now().Add(240*time.Hour))); err != nil {
			t.Fatal(err)
		}
		if _, _, err := ref.store.AddProviderAPIKey(accounts.ProviderOpenRouter, "key", "secret"); err != nil {
			t.Fatal(err)
		}
		ref.providerUpstreams = providers.Set{"openrouter": mustParseURL(t, "https://openrouter.test/api/v1")}
		loaded, err := loadAccountRefAccounts(ref.store, ref.claudeStore, nil)
		if err != nil {
			t.Fatal(err)
		}
		logins := oauthAccounts(loaded) // a list of its own: the daemon writes into the other one
		ref.accounts = loaded
		server := Server{AccountRef: ref, SchedulerRef: selectacct.NewSchedulerRef(selectacct.Scheduler{}), UsageScoreTTL: 30 * time.Second}
		var page []AccountUsageStatus
		looks := func() {
			w := httptest.NewRecorder()
			server.handleUsageStatus(w, httptest.NewRequest(http.MethodGet, "/_subrouter/usage-status", nil))
			mu.Lock()
			defer mu.Unlock()
			if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || len(page) != 3 {
				t.Errorf("usage-status = %d %s, want three accounts", w.Code, w.Body)
			}
		}
		looks()
		server.SchedulerRef.SetUpdatedAt(time.Time{})
		hasLeft, leaves := context.WithCancel(t.Context())
		leaves()
		var all sync.WaitGroup
		for second := range int(span / time.Second) {
			if second < int(span/time.Second)/2 {
				all.Go(looks)
			}
			if second%2 == 0 {
				all.Go(func() { server.refreshUsageScoresIfStale(hasLeft) })
			}
			time.Sleep(time.Second)
			for _, account := range logins {
				score := server.SchedulerRef.Get().ScoreFor(account.Provider, account.ID)
				if age, late := time.Since(score.MeasuredAt), score.WeeklyResetAt.Sub(roll).Abs(); age > usageWindowsTTL+server.UsageScoreTTL+2*time.Second || late > 2*time.Second {
					t.Fatalf("after %d s the score of %s is %v old, and its week rolls %v beside the page's", second, account.ID, age, late)
				}
			}
		}
		all.Wait()
		for url, every := range map[string]time.Duration{claude: usageWindowsTTL, codex: usageWindowsTTL, key: usageStatusCacheTTL} {
			for i, when := range asked[url][1:] {
				if gap := when.Sub(asked[url][i]); gap < every {
					t.Errorf("%s is asked again after %v, and a reading lasts %v", url, gap, every)
				}
			}
			if n, least := len(asked[url]), int(span/usageWindowsTTL); url != key && n < least {
				t.Errorf("%s is asked %d times in %v, want %d", url, n, span, least)
			}
		}
		if last := asked[key][len(asked[key])-1]; time.Since(last) < span/2-usageStatusCacheTTL {
			t.Errorf("the key was asked about %v ago, and nobody has looked for %v", time.Since(last), span/2)
		}
		looks()
		for _, row := range page {
			if row.ID == "codex@example.com" && (row.Credits == nil || row.Credits.Balance != fmt.Sprint(len(asked[codex])) || row.PlanType != "plus" ||
				row.ComplimentaryReset == nil || *row.ComplimentaryReset.Remaining != 3) {
				t.Errorf("the page lacks the credits, the plan or the resets of the last answer: %+v", row)
			}
		}
	})
}

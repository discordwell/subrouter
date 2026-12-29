package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/selectacct"
)

// Capacity marks (PATCHES section 27). The first eight tests are upstream
// manaflow-ai/subrouter's (internal/proxy/codex_capacity_marks_test.go,
// codex_capacity_retry_test.go and codex_overload_test.go, 862a5a5 /
// c9303d3), with the failover's quick same-account retry ported too (fix-up
// 1), so they run as upstream wrote them bar the fork's test-helper
// signatures. The rest are the fork's and pin how the rule slots into the
// hour-long warm rule.

// codexCapacityAttempt is one request the fake pool saw.
type codexCapacityAttempt struct {
	token  string
	marker string
	at     time.Time
}

// fastCapacityGaps shrinks every retry gap so the policy's shape can be
// tested without waiting out real jitter. It also bounds the same-account
// ladder at codexTestStayRetries retries, so tests can count attempts;
// production bounds it only by time. Upstream's helper (#389) also shrinks
// its persist gap, which the fork does not have.
func fastCapacityGaps(config *CodexOverloadFailoverConfig, gap time.Duration) {
	fixed := func() time.Duration { return gap }
	config.sameAccountGap = fixed
	config.switchGap = fixed
	config.stayRetryLimit = codexTestStayRetries
}

// codexTestStayRetries is the same-account retry count tests with fast gaps
// allow.
const codexTestStayRetries = 8

// codexCapacityPool answers capacity failures while fail returns true and
// completes otherwise. fail sees the account token, the request's marker and
// how many attempts the pool has seen before this one (0-based). Ported from
// upstream's codex_capacity_retry_test.go with the marker passed to fail.
func codexCapacityPool(t *testing.T, fail func(token, marker string, index int) bool) (*url.URL, func() []codexCapacityAttempt) {
	t.Helper()
	var mu sync.Mutex
	var seen []codexCapacityAttempt
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		marker := ""
		if _, after, ok := strings.Cut(string(body), `"marker":"`); ok {
			marker, _, _ = strings.Cut(after, `"`)
		}
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		index := len(seen)
		seen = append(seen, codexCapacityAttempt{token: token, marker: marker, at: time.Now()})
		mu.Unlock()
		if fail(token, marker, index) {
			codexEgressWriteOverloaded(w)
			return
		}
		codexEgressWriteCompleted(w, token)
	}))
	t.Cleanup(server.Close)
	poolURL, _ := url.Parse(server.URL)
	return poolURL, func() []codexCapacityAttempt {
		mu.Lock()
		defer mu.Unlock()
		return append([]codexCapacityAttempt(nil), seen...)
	}
}

func codexCapacityPost(t *testing.T, proxyURL, sessionID, marker string) (int, string) {
	t.Helper()
	return codexCapacityPostBody(t, proxyURL, `{"model":"gpt-6-astra","session_id":"`+sessionID+`","marker":"`+marker+`","input":[]}`)
}

func codexCapacityPostBody(t *testing.T, proxyURL, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, proxyURL+"/responses", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	out, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(out)
}

func tokens(attempts []codexCapacityAttempt) []string {
	out := make([]string, 0, len(attempts))
	for _, attempt := range attempts {
		out = append(out, attempt.token)
	}
	return out
}

func lastToken(t *testing.T, seen func() []codexCapacityAttempt) string {
	t.Helper()
	got := tokens(seen())
	if len(got) == 0 {
		t.Fatal("the pool saw no request")
	}
	return got[len(got)-1]
}

// A capacity failure is not quota: it leaves no exhaustion mark, and the
// account's first success on the model clears its capacity mark. Upstream's
// test, unchanged: the success is the failover's quick same-account retry.
func TestCodexCapacityMarkIsNotQuotaAndClearsOnSuccess(t *testing.T) {
	poolURL, _ := codexCapacityPool(t, func(_, _ string, index int) bool { return index == 0 })
	server := codexOverloadServer(t, poolURL, 2, true)
	server.SchedulerRef = selectacct.NewSchedulerRef(server.Scheduler)
	fastCapacityGaps(server.CodexOverloadFailover, 5*time.Millisecond)
	if _, err := server.Sessions.Put("codex", "session-clear", "codex-account-0", ""); err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(server.Handler())
	defer proxy.Close()

	status, body := codexCapacityPost(t, proxy.URL, "session-clear", "a")
	if status != http.StatusOK || !strings.Contains(body, "served-from-oauth-token-0") {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if _, ok := server.SchedulerRef.ExhaustedUntilFor(accounts.ProviderCodex, "codex-account-0", "gpt-6-astra"); ok {
		t.Fatal("capacity failure left a quota exhaustion mark")
	}
	if server.SchedulerRef.CapacityMarks(accounts.ProviderCodex, "gpt-6-astra", "")[selectacct.ScoreKey(accounts.ProviderCodex, "codex-account-0")] > 0 {
		t.Fatal("capacity mark survived the account's success on the same model")
	}
}

// Failures are marked in the request's (model, service tier) pool: the
// first failure and the quick retry's, before the switch. Upstream's test.
// No other test sees a refusal written down for every tier: the account then comes last for chats that it has room for.
func TestCodexCapacityMarkCarriesServiceTier(t *testing.T) {
	poolURL, _ := codexCapacityPool(t, func(token, _ string, _ int) bool { return token == "oauth-token-0" })
	server := codexOverloadServer(t, poolURL, 2, true)
	server.SchedulerRef = selectacct.NewSchedulerRef(server.Scheduler)
	fastCapacityGaps(server.CodexOverloadFailover, 5*time.Millisecond)
	if _, err := server.Sessions.Put("codex", "session-tier", "codex-account-0", ""); err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(server.Handler())
	defer proxy.Close()

	status, body := codexCapacityPostBody(t, proxy.URL, `{"model":"gpt-6-astra","service_tier":"priority","session_id":"session-tier","input":[]}`)
	if status != http.StatusOK || !strings.Contains(body, "served-from-oauth-token-1") {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if failures := server.SchedulerRef.CapacityMarks(accounts.ProviderCodex, "gpt-6-astra", "priority")[selectacct.ScoreKey(accounts.ProviderCodex, "codex-account-0")]; failures < 2 {
		t.Fatalf("priority-tier mark failures=%d, want the repeated failures recorded", failures)
	}
	if server.SchedulerRef.CapacityMarks(accounts.ProviderCodex, "gpt-6-astra", "")[selectacct.ScoreKey(accounts.ProviderCodex, "codex-account-0")] > 0 {
		t.Fatal("priority-tier failure marked the default tier")
	}
}

// A mark on an account lasts as long as the provider says, in a header or in each form of its body. The body
// has to live through the look that tells a failure from an answer.
// No other test sees the body's word on it go unread: the account is then asked again too early, or rests too long.
func TestCodexOverloadMarkTTLHonorsRetryHints(t *testing.T) {
	for name, c := range map[string]struct {
		header, body string
		want         time.Duration
	}{
		"a header":              {"100", `{"error":{"code":"server_is_overloaded"}}`, 100 * time.Second},
		"milliseconds":          {"", `{"type":"response.failed","response":{"error":{"code":"server_is_overloaded","retry_after_ms":100000}}}`, 100 * time.Second},
		"seconds with a letter": {"", `{"error":{"code":"server_is_overloaded","retry_after":"100s"}}`, 100 * time.Second},
		"seconds until it ends": {"", `{"error":{"code":"slow_down","resets_in_seconds":"100"}}`, 100 * time.Second},
		"not a word":            {"", `{"error":{"code":"server_is_overloaded"}}`, config.InForce().CapacityMark.Duration},
	} {
		t.Run(name, func(t *testing.T) {
			pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") != "oauth-token-0" {
					codexEgressWriteCompleted(w, "ok")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if c.header != "" {
					w.Header().Set("Retry-After", c.header)
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, c.body)
			}))
			defer pool.Close()
			server := codexOverloadServer(t, mustParseURL(t, pool.URL), 2, true)
			server.SchedulerRef = selectacct.NewSchedulerRef(server.Scheduler)
			fastCapacityGaps(server.CodexOverloadFailover, 5*time.Millisecond)
			if _, err := server.Sessions.Put("codex", "session-ttl", "codex-account-0", ""); err != nil {
				t.Fatal(err)
			}
			started := time.Now()
			if status, body := codexEgressPost(t, newProxyTestServer(t, server.Handler()).URL, "session-ttl"); status != http.StatusOK {
				t.Fatalf("status=%d body=%s", status, body)
			}
			marks := server.SchedulerRef.CapacityMarkList()
			if len(marks) != 1 || marks[0].AccountID != "codex-account-0" {
				t.Fatalf("marks %+v, want one on the account that refused", marks)
			}
			if off := (marks[0].Until.Sub(started) - c.want).Abs(); off > time.Duration(codexCapacityMarkJitter*float64(c.want))+2*time.Second {
				t.Fatalf("marked for %v, want about %v", marks[0].Until.Sub(started), c.want)
			}
		})
	}
}

// --- the fork's: how capacity eviction slots into the hour-long warm rule ---

// The warm rule, end to end on real traffic. Account 0 carries a warm session
// ("warm"); other sessions pinned to it hit capacity failures.
//
//   - One failure: hit-1's request is shed once and the failover's quick
//     same-account retry serves it on account 0. Nobody moves -- not warm, and
//     not hit-1 either, whose cache is on account 0 too. Before the port the
//     failure wrote a pool exhaustion mark, which reads as Evicted, and moved
//     every warm session on the account; before fix-up 1 the failing session
//     itself switched accounts on that first failure.
//   - Two consecutive failures: hit-2's request is shed, and shed again on the
//     quick retry, so account 0 is capacity-evicting. The failover serves
//     hit-2 on account 1 (and moves it), and warm's next turn moves to account
//     1, which is not shedding and can hold it. That is upstream's rule as
//     written, and the owner's one approved exception to the warm rule.
//
// Compiles against the pre-port tree and fails there on the first claim.
func TestWarmCodexSessionMovesOnlyAfterRepeatedCapacityFailures(t *testing.T) {
	var shedMu sync.Mutex
	shedOnce := map[string]bool{}
	poolURL, seen := codexCapacityPool(t, func(token, marker string, _ int) bool {
		if token != "oauth-token-0" {
			return false
		}
		switch marker {
		case "shed":
			return true
		case "shed-once":
			shedMu.Lock()
			defer shedMu.Unlock()
			if shedOnce[marker] {
				return false
			}
			shedOnce[marker] = true
			return true
		}
		return false
	})
	server := codexOverloadServer(t, poolURL, 2, true)
	server.SchedulerRef = selectacct.NewSchedulerRef(server.Scheduler)
	fastCapacityGaps(server.CodexOverloadFailover, 5*time.Millisecond)
	for _, id := range []string{"warm", "hit-1", "hit-2"} {
		if _, err := server.Sessions.Put("codex", id, "codex-account-0", ""); err != nil {
			t.Fatal(err)
		}
	}
	proxy := httptest.NewServer(server.Handler())
	defer proxy.Close()

	// One capacity failure on account 0; the quick retry serves hit-1 there.
	if status, body := codexCapacityPost(t, proxy.URL, "hit-1", "shed-once"); status != http.StatusOK || !strings.Contains(body, "served-from-oauth-token-0") {
		t.Fatalf("hit-1 status=%d body=%s, want its own account to serve the quick retry", status, body)
	}
	if assignment, _ := server.Sessions.Get("codex", "hit-1"); assignment.AccountID != "codex-account-0" {
		t.Fatalf("hit-1 pinned to %q after ONE capacity failure, want codex-account-0 (its cache)", assignment.AccountID)
	}
	if status, body := codexCapacityPost(t, proxy.URL, "warm", "ok"); status != http.StatusOK {
		t.Fatalf("warm status=%d body=%s", status, body)
	}
	if got := lastToken(t, seen); got != "oauth-token-0" {
		t.Fatalf("warm session moved after ONE capacity failure on its account: pool saw %v", tokens(seen()))
	}
	if assignment, _ := server.Sessions.Get("codex", "warm"); assignment.AccountID != "codex-account-0" {
		t.Fatalf("warm session pinned to %q after one failure, want codex-account-0", assignment.AccountID)
	}

	// While it is marked, no new chat begins there.
	server.SchedulerRef.MarkCapacityReasonUntil(accounts.ProviderCodex, "codex-account-0", "gpt-6-astra", "", "", time.Now().Add(time.Minute))
	for i := range 4 {
		if codexCapacityPost(t, proxy.URL, fmt.Sprintf("new-%d", i), "ok"); lastToken(t, seen) != "oauth-token-1" {
			t.Fatalf("a new session began on the marked account: pool saw %v", tokens(seen()))
		}
	}
	server.SchedulerRef.ClearCapacity(accounts.ProviderCodex, "codex-account-0", "gpt-6-astra")

	// Two in a row: hit-2 is shed, and shed again on the quick retry.
	if status, body := codexCapacityPost(t, proxy.URL, "hit-2", "shed"); status != http.StatusOK || !strings.Contains(body, "served-from-oauth-token-1") {
		t.Fatalf("hit-2 status=%d body=%s", status, body)
	}
	if got := strings.Join(tokens(seen()), ","); !strings.HasSuffix(got, "oauth-token-0,oauth-token-0,oauth-token-1") {
		t.Fatalf("pool saw %s, want hit-2 on account 0 twice, then account 1", got)
	}
	if assignment, _ := server.Sessions.Get("codex", "hit-2"); assignment.AccountID != "codex-account-1" {
		t.Fatalf("hit-2 pinned to %q, want it moved with the failover to codex-account-1", assignment.AccountID)
	}
	if status, body := codexCapacityPost(t, proxy.URL, "warm", "ok"); status != http.StatusOK || !strings.Contains(body, "served-from-oauth-token-1") {
		t.Fatalf("warm status=%d body=%s, want it moved to account 1", status, body)
	}
	if got := lastToken(t, seen); got != "oauth-token-1" {
		t.Fatalf("warm session stayed on an account with two consecutive capacity failures: pool saw %v", tokens(seen()))
	}
	if assignment, _ := server.Sessions.Get("codex", "warm"); assignment.AccountID != "codex-account-1" {
		t.Fatalf("warm session pinned to %q after the move, want codex-account-1", assignment.AccountID)
	}
}

// Released by capacity eviction, a session still moves only to an account
// that is not shedding this pool and can hold the session; with none, it
// keeps its account and its cache (keepCapacityEvictedSession, the capacity
// half of upstream's keepConstrainedStickyAssignment).
func TestCapacityEvictedCodexSessionStaysWhenNoAccountIsBetter(t *testing.T) {
	t.Run("every other account is shedding too", func(t *testing.T) {
		poolURL, seen := codexCapacityPool(t, func(string, string, int) bool { return false })
		server := codexOverloadServer(t, poolURL, 2, true)
		server.SchedulerRef = selectacct.NewSchedulerRef(server.Scheduler)
		until := time.Now().Add(time.Minute)
		server.SchedulerRef.MarkCapacityReasonUntil(accounts.ProviderCodex, "codex-account-0", "gpt-6-astra", "", "", until)
		server.SchedulerRef.MarkCapacityReasonUntil(accounts.ProviderCodex, "codex-account-0", "gpt-6-astra", "", "", until)
		server.SchedulerRef.MarkCapacityReasonUntil(accounts.ProviderCodex, "codex-account-1", "gpt-6-astra", "", "", until)
		if _, err := server.Sessions.Put("codex", "stay", "codex-account-0", ""); err != nil {
			t.Fatal(err)
		}
		proxy := httptest.NewServer(server.Handler())
		defer proxy.Close()
		if status, body := codexCapacityPost(t, proxy.URL, "stay", "a"); status != http.StatusOK {
			t.Fatalf("status=%d body=%s", status, body)
		}
		if got := lastToken(t, seen); got != "oauth-token-0" {
			t.Fatalf("capacity-evicted session moved to an account that is shedding too: %v", tokens(seen()))
		}
	})
	t.Run("the unmarked account cannot hold the session", func(t *testing.T) {
		poolURL, seen := codexCapacityPool(t, func(string, string, int) bool { return false })
		server := codexOverloadServer(t, poolURL, 2, true)
		// Both below the new-session floor, neither spent: the unmarked one
		// outranks the marked one but could not keep a session either.
		server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "codex-account-0", Provider: accounts.ProviderCodex, Headroom: 0.5, ShortHeadroom: 0.03},
			{AccountID: "codex-account-1", Provider: accounts.ProviderCodex, Headroom: 0.5, ShortHeadroom: 0.03},
		}))
		until := time.Now().Add(time.Minute)
		server.SchedulerRef.MarkCapacityReasonUntil(accounts.ProviderCodex, "codex-account-0", "gpt-6-astra", "", "", until)
		server.SchedulerRef.MarkCapacityReasonUntil(accounts.ProviderCodex, "codex-account-0", "gpt-6-astra", "", "", until)
		if _, err := server.Sessions.Put("codex", "stay", "codex-account-0", ""); err != nil {
			t.Fatal(err)
		}
		proxy := httptest.NewServer(server.Handler())
		defer proxy.Close()
		if status, body := codexCapacityPost(t, proxy.URL, "stay", "a"); status != http.StatusOK {
			t.Fatalf("status=%d body=%s", status, body)
		}
		if got := lastToken(t, seen); got != "oauth-token-0" {
			t.Fatalf("capacity-evicted session moved to an account that cannot hold it: %v", tokens(seen()))
		}
	})
}

// The owner's holdout still wins. Upstream keeps a capacity-evicted session
// whenever its account is not Exhausted; an account inside its owner's
// holdout is Evicted but not Exhausted, and no session may stay there
// (PATCHES section 20). The fork's guard is !Evicted, so the session leaves
// even though the only other account is shedding too.
func TestCapacityEvictedCodexSessionInHoldoutIsNotKept(t *testing.T) {
	poolURL, seen := codexCapacityPool(t, func(string, string, int) bool { return false })
	server := codexOverloadServer(t, poolURL, 2, true)
	server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
		// Past the final day, where the holdout is lifted (PATCHES §60).
		{AccountID: "codex-account-0", Provider: accounts.ProviderCodex, Fresh: true, Headroom: 0.9, ShortHeadroom: 0.9,
			WeeklyHeadroom: 0.04, WeeklyRemaining: 0.04, WeeklyResetAt: time.Now().Add(30 * time.Hour)},
		{AccountID: "codex-account-1", Provider: accounts.ProviderCodex, Fresh: true, Headroom: 0.9, ShortHeadroom: 0.9,
			WeeklyHeadroom: 0.3, WeeklyRemaining: 0.3, WeeklyResetAt: time.Now().Add(100 * time.Hour)},
	}))
	server.AccountReserves = keeping(map[string]float64{"codex-account-0": 0.05})
	until := time.Now().Add(time.Minute)
	server.SchedulerRef.MarkCapacityReasonUntil(accounts.ProviderCodex, "codex-account-0", "gpt-6-astra", "", "", until)
	server.SchedulerRef.MarkCapacityReasonUntil(accounts.ProviderCodex, "codex-account-0", "gpt-6-astra", "", "", until)
	server.SchedulerRef.MarkCapacityReasonUntil(accounts.ProviderCodex, "codex-account-1", "gpt-6-astra", "", "", until)
	if _, err := server.Sessions.Put("codex", "held", "codex-account-0", ""); err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(server.Handler())
	defer proxy.Close()
	if status, body := codexCapacityPost(t, proxy.URL, "held", "a"); status != http.StatusOK {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if got := lastToken(t, seen); got != "oauth-token-1" {
		t.Fatalf("capacity-evicted session was kept inside its owner's holdout: %v", tokens(seen()))
	}
}

// Marks are Codex-only. A Claude scheduler never carries them, even for a
// Claude profile sharing its ID with a capacity-evicting Codex account, so
// Claude sessions see exactly the warm rule.
func TestCapacityMarksAttachOnlyToCodexSelection(t *testing.T) {
	ref := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	until := time.Now().Add(time.Minute)
	ref.MarkCapacityReasonUntil(accounts.ProviderCodex, "same@example.com", "gpt-6-astra", "", "", until)
	ref.MarkCapacityReasonUntil(accounts.ProviderCodex, "same@example.com", "gpt-6-astra", "", "", until)
	server := Server{SchedulerRef: ref}
	claude := server.withCapacityMarks(ref.Get(), accounts.ProviderClaude, "gpt-6-astra", "")
	if claude.CapacityEvicting(accounts.ProviderClaude, "same@example.com") ||
		claude.CapacityFailures(accounts.ProviderCodex, "same@example.com") != 0 {
		t.Fatal("capacity marks attached to a Claude selection")
	}
	codex := server.withCapacityMarks(ref.Get(), accounts.ProviderCodex, "gpt-6-astra", "")
	if !codex.CapacityEvicting(accounts.ProviderCodex, "same@example.com") {
		t.Fatal("fixture drift: the Codex selection did not see the marks")
	}
}

// The failover's replacement pick ranks capacity marks too, scoped to the
// request's service tier (carried to oauthRetryCandidate on the context):
// account 1 shedding the priority tier is passed over for a priority request
// and still used for a default-tier one.
func TestCodexOverloadFailoverReplacementAvoidsCapacityMarkedAccount(t *testing.T) {
	for _, test := range []struct {
		name, tier, want string
	}{
		{"same tier: skip the shedding account", "priority", "oauth-token-2"},
		{"other tier: the mark does not apply", "", "oauth-token-1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			poolURL, seen := codexCapacityPool(t, func(token, _ string, _ int) bool { return token == "oauth-token-0" })
			server := codexOverloadServer(t, poolURL, 3, true)
			server.SchedulerRef = selectacct.NewSchedulerRef(server.Scheduler)
			fastCapacityGaps(server.CodexOverloadFailover, 5*time.Millisecond)
			// One priority-tier mark on account 1. Unmarked, the pick among
			// the untried accounts is account 1 (ties order by id).
			until := time.Now().Add(time.Minute)
			server.SchedulerRef.MarkCapacityReasonUntil(accounts.ProviderCodex, "codex-account-1", "gpt-6-astra", "priority", "", until)
			if _, err := server.Sessions.Put("codex", "replace", "codex-account-0", ""); err != nil {
				t.Fatal(err)
			}
			proxy := httptest.NewServer(server.Handler())
			defer proxy.Close()
			body := `{"model":"gpt-6-astra","session_id":"replace","input":[]}`
			if test.tier != "" {
				body = `{"model":"gpt-6-astra","service_tier":"` + test.tier + `","session_id":"replace","input":[]}`
			}
			if status, out := codexCapacityPostBody(t, proxy.URL, body); status != http.StatusOK {
				t.Fatalf("status=%d body=%s", status, out)
			}
			if got := tokens(seen()); len(got) != 3 || got[0] != "oauth-token-0" || got[1] != "oauth-token-0" || got[2] != test.want {
				t.Fatalf("pool saw %v, want account 0 twice (the quick retry), then %s", got, test.want)
			}
		})
	}
}

// A websocket session whose account keeps shedding the model leaves it after
// two consecutive failures, like an HTTP session -- even though Codex's
// upgrade names no model. The 1012 reroute records the model it marked
// against the session, and the reconnect reads that model's marks
// (codexCapacityMarksModel, fix-up 1). Without it the reconnect read the
// marks of model "" (none), came back to the shedding account every time,
// and once the 3-reroute budget was spent every later capacity failure
// reached the client. Before the port, the account-wide exhaustion mark moved
// the session on the FIRST failure instead.
func TestCodexWebSocketSessionLeavesPersistentlySheddingAccountWithoutModelHeader(t *testing.T) {
	const failed = `{"type":"response.failed","response":{"error":{"code":"server_is_overloaded","message":"Selected model is at capacity."}}}`
	const done = `{"type":"response.completed","response":{"id":"r"}}`
	for name, c := range map[string]struct {
		refusals    int // of the first account
		turns, sent string
		lives       string
		counted     string
	}{
		"one failure": {1, "1012 done done", "a a a", "a", `"account_switches":0,"exhausted":0,"marks":1,"same_account_retries":1`},
		"each time":   {1000, "1012 1012 done done", "a a b b", "b", `"account_switches":1,"exhausted":0,"marks":2,"same_account_retries":1`},
	} {
		t.Run(name, func(t *testing.T) {
			refusals := c.refusals
			pool := newPooled(t, onSockets(func(login string) []string {
				if refusals--; login == "a" && refusals >= 0 {
					return []string{failed}
				}
				return []string{done}
			}), []accounts.Account{codexLogin("a"), codexLogin("b")}, scored("a", 0.8), scored("b", 0.8))
			var turns []string
			for range strings.Fields(c.turns) {
				// Codex names no model when it opens a socket.
				conn := pool.socket("/v1/responses", "X-Subrouter-Session", "chat")
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6-astra","service_tier":"priority"}`))
				_, body, err := conn.ReadMessage()
				if failures := pool.marks.CapacityMarks(accounts.ProviderCodex, "gpt-6-astra", "priority")[selectacct.ScoreKey(accounts.ProviderCodex, "a")]; websocket.IsCloseError(err, websocket.CloseServiceRestart) {
					turns = append(turns, "1012")
					if failures == 0 {
						t.Error("the refusal left no mark on the tier that the turn asked for")
					}
				} else if string(body) == done {
					turns = append(turns, "done")
					if c.lives == "a" && failures != 0 {
						t.Error("an answer did not end the mark")
					}
				}
				_ = conn.Close()
			}
			if got := strings.Join(turns, " "); got != c.turns {
				t.Errorf("the turns ended as %q, want %q", got, c.turns)
			}
			if _, page := pool.ask("GET", "/_subrouter/traffic", ""); !strings.Contains(strings.Join(strings.Fields(page), ""), c.counted) {
				t.Errorf("the traffic page does not count %s:\n%s", c.counted, page)
			}
			pool.wants(c.sent, c.lives)
			if _, spent := pool.marks.ExhaustedUntilFor(accounts.ProviderCodex, "a", ""); spent {
				t.Error("no room for a model was taken for a spent account")
			}
		})
	}
}

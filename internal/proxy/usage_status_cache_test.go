package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
)

type usageRoundTripper struct {
	calls     int
	responses []*http.Response
}

type blockingUsageRoundTripper struct {
	started chan struct{}
	release chan struct{}
	mu      sync.Mutex
	calls   int
}

func (u *blockingUsageRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	u.mu.Lock()
	u.calls++
	first := u.calls == 1
	u.mu.Unlock()
	if first {
		close(u.started)
		<-u.release
	}
	return usageOKResponse(), nil
}

// waitingContext closes waiting the first time a caller asks for Done, which
// a caller does when it starts waiting on something it may give up on.
type waitingContext struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (c *waitingContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func (u *usageRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	u.calls++
	if len(u.responses) == 0 {
		return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
	}
	res := u.responses[0]
	if len(u.responses) > 1 {
		u.responses = u.responses[1:]
	}
	return res, nil
}

func usageOKResponse() *http.Response {
	// Include both provider shapes because the shared transport is used by
	// Claude and Codex account fixtures. Codex must expose real quota windows;
	// an empty rate_limit is now treated as unknown rather than 100% available.
	body := `{"five_hour":{"utilization":10.0,"resets_at":"2030-01-01T00:00:00+00:00"},"seven_day":{"utilization":5.0,"resets_at":"2030-01-02T00:00:00+00:00"},"rate_limit":{"primary_window":{"used_percent":10.0,"limit_window_seconds":18000},"secondary_window":{"used_percent":5.0,"limit_window_seconds":604800}}}`
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

func usage429Response() *http.Response {
	return &http.Response{StatusCode: http.StatusTooManyRequests, Status: "429 Too Many Requests", Body: io.NopCloser(strings.NewReader(`{"type":"error"}`)), Header: http.Header{}}
}

func cacheTestAccountRef(t *testing.T, transport http.RoundTripper) *AccountRef {
	t.Helper()
	dir := t.TempDir()
	claudeDir := filepath.Join(dir, ".subrouter", "codex")
	profileDir := filepath.Join(claudeDir, "claude", "_ptest")
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatal(err)
	}
	profiles := map[string]any{
		"profiles": map[string]any{
			"claude@example.com": map[string]any{"name": "claude@example.com", "dir": "_ptest"},
		},
	}
	body, err := json.Marshal(profiles)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, "claude.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(time.Hour).UnixMilli()
	credential := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok","refreshToken":"ref","expiresAt":%d,"subscriptionType":"max"}}`, expires)
	if err := os.WriteFile(filepath.Join(profileDir, ".credentials.json"), []byte(credential), 0o600); err != nil {
		t.Fatal(err)
	}
	return &AccountRef{
		store:       accounts.CodexStore{Dir: filepath.Join(dir, "codex-accounts")},
		claudeStore: agentclaude.Store{Dir: claudeDir},
		client:      &http.Client{Transport: transport},
	}
}

func TestUsageStatusesCachesWithinTTL(t *testing.T) {
	transport := &usageRoundTripper{responses: []*http.Response{usageOKResponse()}}
	ref := cacheTestAccountRef(t, transport)
	first := ref.UsageStatuses(context.Background())
	callsAfterFirst := transport.calls
	second := ref.UsageStatuses(context.Background())
	if transport.calls != callsAfterFirst {
		t.Fatalf("second call within TTL hit upstream (%d -> %d calls)", callsAfterFirst, transport.calls)
	}
	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("statuses = %d/%d, want 1/1", len(first), len(second))
	}
	if len(second[0].Windows) == 0 {
		t.Fatal("cached status lost usage windows")
	}
}

func TestUsageStatusesFreshSharesConcurrentSweep(t *testing.T) {
	transport := &blockingUsageRoundTripper{started: make(chan struct{}), release: make(chan struct{})}
	ref := cacheTestAccountRef(t, transport)
	first := make(chan []AccountUsageStatus, 1)
	go func() { first <- ref.UsageStatusesFresh(context.Background()) }()
	<-transport.started
	// Release the first sweep only once the second request waits on it. A
	// second request that arrives after the sweep ended rightly starts its own,
	// and on a busy machine the second goroutine often arrived that late.
	waiting := &waitingContext{Context: context.Background(), waiting: make(chan struct{})}
	second := make(chan []AccountUsageStatus, 1)
	go func() { second <- ref.UsageStatusesFresh(waiting) }()
	var secondRows []AccountUsageStatus
	select {
	case <-waiting.waiting:
		close(transport.release)
		secondRows = <-second
	case secondRows = <-second:
		close(transport.release)
		t.Fatalf("second fresh request returned %d rows without waiting for the sweep in flight", len(secondRows))
	case <-time.After(10 * time.Second):
		close(transport.release)
		t.Fatal("second fresh request neither returned nor watched its context for 10 s")
	}
	if got := <-first; len(got) != 1 {
		t.Fatalf("first fresh sweep returned %d rows, want 1", len(got))
	}
	if len(secondRows) != 1 {
		t.Fatalf("second fresh sweep returned %d rows, want 1", len(secondRows))
	}
	transport.mu.Lock()
	calls := transport.calls
	transport.mu.Unlock()
	if calls != 2 {
		t.Fatalf("concurrent fresh status requests made %d provider calls, want one shared usage sweep (two provider endpoints)", calls)
	}
}

func TestUsageStatusesPreservesProviderObservationTimeOnWindowCacheHit(t *testing.T) {
	transport := &usageRoundTripper{responses: []*http.Response{usageOKResponse()}}
	ref := cacheTestAccountRef(t, transport)
	first := ref.UsageStatuses(context.Background())
	if len(first) != 1 || first[0].UsageFetchedAt.IsZero() {
		t.Fatalf("first sweep missing usage observation time: %+v", first)
	}
	callsAfterFirst := transport.calls
	ref.InvalidateUsageStatusCache()
	second := ref.UsageStatuses(context.Background())
	if transport.calls != callsAfterFirst {
		t.Fatalf("window cache hit contacted upstream (%d -> %d calls)", callsAfterFirst, transport.calls)
	}
	if !second[0].UsageFresh {
		t.Fatal("window cache hit was not marked fresh")
	}
	if !second[0].UsageFetchedAt.Equal(first[0].UsageFetchedAt) {
		t.Fatalf("cache-hit observation time = %s, want original %s", second[0].UsageFetchedAt, first[0].UsageFetchedAt)
	}
}

func claudeFullUsageResponse(used float64) *http.Response {
	body := fmt.Sprintf(`{"five_hour":{"utilization":%.1f,"resets_at":"2030-01-01T00:00:00+00:00"},"seven_day":{"utilization":5.0,"resets_at":"2030-01-02T00:00:00+00:00"},"seven_day_oauth_apps":{"utilization":20.0,"resets_at":"2030-01-03T00:00:00+00:00"}}`, used)
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

func TestUsageStatusThrottleSurvivesOAuthRefreshAndClearsOnReLogin(t *testing.T) {
	transport := &usageRoundTripper{responses: []*http.Response{
		{
			StatusCode: http.StatusTooManyRequests,
			Status:     "429 Too Many Requests",
			Header:     http.Header{"Retry-After": []string{"1800"}},
			Body:       io.NopCloser(strings.NewReader("{}")),
		},
		claudeFullUsageResponse(22),
	}}
	ref := cacheTestAccountRef(t, transport)
	handler := Server{AccountRef: ref}.Handler()
	read := func(path string) AccountUsageStatus {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, response.Code, response.Body.String())
		}
		var statuses []AccountUsageStatus
		if err := json.Unmarshal(response.Body.Bytes(), &statuses); err != nil {
			t.Fatal(err)
		}
		if len(statuses) != 1 {
			t.Fatalf("GET %s returned %d statuses", path, len(statuses))
		}
		return statuses[0]
	}

	first := read("/_subrouter/usage-status")
	if !first.UsageThrottled || transport.calls != 1 {
		t.Fatalf("initial throttle: status=%+v calls=%d", first, transport.calls)
	}
	old := ref.All()[0]
	refreshed := old
	refreshed.Token = "tok-after-refresh"
	refreshed.CredentialVersion = "refresh-chain"
	ref.replace(refreshed)
	second := read("/_subrouter/usage-status?refresh=1")
	if !second.UsageThrottled || transport.calls != 1 {
		t.Fatalf("OAuth refresh bypassed account throttle: status=%+v calls=%d", second, transport.calls)
	}

	ref.invalidateReplacedAccountUsage([]accounts.Account{old}, []accounts.Account{refreshed})
	third := read("/_subrouter/usage-status?refresh=1")
	if third.UsageThrottled || len(third.Windows) == 0 || transport.calls != 2 {
		t.Fatalf("re-login did not clear account throttle: status=%+v calls=%d", third, transport.calls)
	}
}

func TestUsageStatusSnapshotQueryReusesLastSweep(t *testing.T) {
	transport := &usageRoundTripper{responses: []*http.Response{usageOKResponse(), usageOKResponse()}}
	ref := cacheTestAccountRef(t, transport)
	handler := Server{AccountRef: ref}.Handler()

	first := httptest.NewRecorder()
	handler.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/_subrouter/usage-status?snapshot=1", nil))
	if first.Code != http.StatusOK {
		t.Fatalf("first snapshot = %d: %s", first.Code, first.Body.String())
	}
	callsAfterFirst := transport.calls
	second := httptest.NewRecorder()
	handler.ServeHTTP(second, httptest.NewRequest(http.MethodGet, "/_subrouter/usage-status?snapshot=1", nil))
	if second.Code != http.StatusOK {
		t.Fatalf("second snapshot = %d: %s", second.Code, second.Body.String())
	}
	if transport.calls != callsAfterFirst {
		t.Fatalf("snapshot read started another upstream sweep (%d -> %d calls)", callsAfterFirst, transport.calls)
	}
	ref.usageStatusMu.Lock()
	ref.usageStatusAt = time.Now().Add(-time.Hour)
	ref.usageStatusMu.Unlock()
	third := httptest.NewRecorder()
	handler.ServeHTTP(third, httptest.NewRequest(http.MethodGet, "/_subrouter/usage-status?snapshot=1", nil))
	if third.Code != http.StatusOK {
		t.Fatalf("aged snapshot = %d: %s", third.Code, third.Body.String())
	}
	if transport.calls != callsAfterFirst {
		t.Fatalf("aged snapshot read started another upstream sweep (%d -> %d calls)", callsAfterFirst, transport.calls)
	}
}

// Somebody signs in to a new account with a command and looks at the page. The
// daemon has seen no turn since, and the rows of the last sweep are fresh.
func TestTheStatusPageShowsAnAccountThatWasJustAdded(t *testing.T) {
	root := t.TempDir()
	claudeStore := agentclaude.Store{Dir: root}
	signIn := func(name string) {
		t.Helper()
		if err := WithAccountDiskMutationPublication(context.Background(), root, func(publish func() error) error {
			return errors.Join(publish(), claudeStore.ImportProfileCredential(name, agentclaude.CredentialInfo{
				AccessToken: "access-" + name, RefreshToken: "refresh-" + name, ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
			}))
		}); err != nil {
			t.Fatal(err)
		}
	}
	signIn("work")
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return usageOKResponse(), nil })}
	ref, err := OpenAccountRef(accounts.CodexStore{Dir: filepath.Join(root, "accounts")}, claudeStore, client)
	if err != nil {
		t.Fatal(err)
	}
	page := func() string {
		answer := httptest.NewRecorder()
		Server{AccountRef: ref}.Handler().ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/_subrouter/usage-status", nil))
		return answer.Body.String()
	}
	if before := page(); !strings.Contains(before, `"work"`) || strings.Contains(before, `"play"`) {
		t.Fatalf("the page before: %s", before)
	}
	signIn("play")
	if after := page(); !strings.Contains(after, `"work"`) || !strings.Contains(after, `"play"`) {
		t.Fatalf("the page after the sign-in: %s", after)
	}
}

// After a restart each reading keeps the time at which it was taken, and a
// login that has changed since has none.
func TestUsageStatusSnapshotRejectsCredentialRotation(t *testing.T) {
	first := cacheTestAccountRef(t, &usageRoundTripper{responses: []*http.Response{usageOKResponse()}})
	statuses := first.UsageStatuses(context.Background())
	if len(statuses) != 1 {
		t.Fatalf("initial statuses = %+v, want one row", statuses)
	}
	restarted := func(credentialVersion string) []AccountUsageStatus {
		all := first.All()
		all[0].CredentialVersion = credentialVersion
		second := &AccountRef{accounts: all, store: first.store, claudeStore: first.claudeStore, client: &http.Client{Transport: &usageRoundTripper{}}}
		second.restoreUsageStatusSnapshot()
		rows, _ := second.UsageStatusSnapshot()
		return rows
	}
	if rows := restarted(first.All()[0].CredentialVersion); len(rows) != 1 || !rows[0].UsageFetchedAt.Equal(statuses[0].UsageFetchedAt) {
		t.Fatalf("after a restart: %+v, want the reading of %s", rows, statuses[0].UsageFetchedAt)
	}
	if rows := restarted("rotated-credential"); len(rows) != 0 {
		t.Fatalf("a changed login has the old one's reading: %+v", rows)
	}
}

func TestUsageStatusSnapshotRejectsDiskGenerationChange(t *testing.T) {
	transport := &usageRoundTripper{responses: []*http.Response{usageOKResponse()}}
	first := cacheTestAccountRef(t, transport)
	first.diskGeneration = "old-generation"
	if statuses := first.UsageStatuses(context.Background()); len(statuses) != 1 {
		t.Fatalf("initial statuses = %+v, want one row", statuses)
	}
	second := &AccountRef{
		accounts:       first.All(),
		diskGeneration: "new-generation",
		store:          first.store,
		claudeStore:    first.claudeStore,
		client:         &http.Client{Transport: &usageRoundTripper{}},
	}
	second.restoreUsageStatusSnapshot()
	if _, ok := second.UsageStatusSnapshot(); ok {
		t.Fatal("snapshot survived an account disk generation change")
	}
}

// Upstream's version started from no snapshot at all and expected the score
// refresh to create one. In this fork the refresh only updates rows a sweep
// published (RefreshUsageStatusSnapshotFromWindows): the sweep row comes
// first here, and TestUsageStatusWindowRefreshNeverStandsInForASweep pins
// the no-snapshot case.
func TestRefreshUsageStatusSnapshotFromWindowsPublishesResetWindows(t *testing.T) {
	ref := cacheTestAccountRef(t, &usageRoundTripper{})
	ref.accounts = []accounts.Account{{
		ID: "claude@example.com", Provider: accounts.ProviderClaude,
		AuthMode: accounts.AuthModeOAuth, Email: "claude@example.com",
	}}
	observedAt := time.Now().Add(-time.Minute).UTC()
	ref.usageStatusCache = []AccountUsageStatus{{
		AccountStatus: AccountStatus{ID: "claude@example.com", Provider: accounts.ProviderClaude,
			AuthMode: accounts.AuthModeOAuth, AuthChecked: true, AuthValid: true},
		UsageFetchedAt: observedAt.Add(-time.Hour),
	}}
	ref.usageWindows = map[string]usageWindowsEntry{
		"claude@example.com\x00claude": {
			windows: []accounts.UsageWindow{{
				Name: "7d", UsedPercent: 100, LimitWindowSeconds: 604800,
				ResetAfterSeconds: 3600,
			}},
			at: observedAt,
		},
	}
	ref.RefreshUsageStatusSnapshotFromWindows(selectacct.Score{
		AccountID: "claude@example.com", Provider: accounts.ProviderClaude, Fresh: true,
	})
	statuses, ok := ref.UsageStatusSnapshot()
	if !ok || len(statuses) != 1 {
		t.Fatalf("snapshot = (%+v, %v), want one published status", statuses, ok)
	}
	if len(statuses[0].Windows) != 1 || statuses[0].Windows[0].Name != "7d" {
		t.Fatalf("snapshot windows = %+v, want cached weekly window", statuses[0].Windows)
	}
	if !statuses[0].UsageFresh || !statuses[0].UsageFetchedAt.Equal(observedAt) {
		t.Fatalf("snapshot freshness = %v at %s, want fresh at %s", statuses[0].UsageFresh, statuses[0].UsageFetchedAt, observedAt)
	}
	ref.usageWindows["claude@example.com\x00claude"] = usageWindowsEntry{
		windows: []accounts.UsageWindow{{Name: "7d", UsedPercent: 50}},
		at:      observedAt.Add(-time.Minute),
	}
	ref.RefreshUsageStatusSnapshotFromWindows(selectacct.Score{
		AccountID: "claude@example.com", Provider: accounts.ProviderClaude, Fresh: true,
	})
	statuses, _ = ref.UsageStatusSnapshot()
	if !statuses[0].UsageFetchedAt.Equal(observedAt) || statuses[0].Windows[0].UsedPercent != 100 {
		t.Fatalf("older score refresh regressed snapshot: %+v", statuses[0])
	}
	body, err := os.ReadFile(usageStatusSnapshotPath(ref.store))
	if err != nil {
		t.Fatalf("read persisted usage snapshot: %v", err)
	}
	var persisted durableUsageStatusSnapshot
	if err := json.Unmarshal(body, &persisted); err != nil {
		t.Fatalf("decode persisted usage snapshot: %v", err)
	}
	if len(persisted.Rows) != 1 || !persisted.Rows[0].Status.UsageFetchedAt.Equal(observedAt) {
		t.Fatalf("persisted snapshot regressed observation: %+v", persisted.Rows)
	}
}

func TestRefreshUsageStatusSnapshotFromWindowsPreservesAccountWindowsOnPartialRefresh(t *testing.T) {
	ref := cacheTestAccountRef(t, &usageRoundTripper{})
	ref.accounts = []accounts.Account{{
		ID: "claude@example.com", Provider: accounts.ProviderClaude,
		AuthMode: accounts.AuthModeOAuth, Email: "claude@example.com",
	}}
	oldAt := time.Now().Add(-2 * time.Minute).UTC()
	newAt := oldAt.Add(time.Minute)
	ref.usageStatusCache = []AccountUsageStatus{{
		AccountStatus: AccountStatus{ID: "claude@example.com", Provider: accounts.ProviderClaude},
		Windows: []accounts.UsageWindow{
			{Name: "5h", UsedPercent: 35, LimitWindowSeconds: int64(5 * time.Hour / time.Second), ResetAfterSeconds: 3600},
			{Name: "7d", UsedPercent: 20, LimitWindowSeconds: int64(7 * 24 * time.Hour / time.Second), ResetAfterSeconds: 3600},
		},
		UsageFetchedAt: oldAt,
	}}
	ref.usageWindows = map[string]usageWindowsEntry{
		"claude@example.com\x00claude": {
			// The supplemental/model-specific observation is newer but does not
			// contain the account-wide windows the status table renders.
			windows: []accounts.UsageWindow{{
				Name: "opus-weekly", Feature: models.Opus,
				UsedPercent: 60, LimitWindowSeconds: int64(7 * 24 * time.Hour / time.Second),
			}},
			at: newAt,
		},
	}
	ref.RefreshUsageStatusSnapshotFromWindows(selectacct.Score{
		AccountID: "claude@example.com", Provider: accounts.ProviderClaude, Fresh: true,
	})
	statuses, ok := ref.UsageStatusSnapshot()
	if !ok || len(statuses) != 1 {
		t.Fatalf("snapshot = (%+v, %v), want one published status", statuses, ok)
	}
	if !statuses[0].UsageFetchedAt.Equal(oldAt) {
		t.Fatalf("partial refresh observation time = %s, want account observation %s", statuses[0].UsageFetchedAt, oldAt)
	}
	if len(statuses[0].Windows) != 3 {
		t.Fatalf("partial refresh windows = %+v, want account and model buckets", statuses[0].Windows)
	}
	if statuses[0].Windows[0].UsedPercent != 35 || statuses[0].Windows[1].UsedPercent != 20 {
		t.Fatalf("partial refresh erased account windows: %+v", statuses[0].Windows)
	}
	if statuses[0].Windows[2].Feature != models.Opus || statuses[0].Windows[2].UsedPercent != 60 {
		t.Fatalf("partial refresh did not publish model bucket: %+v", statuses[0].Windows)
	}
}

func TestMergeUsageStatusesExpiresFromProviderObservationTime(t *testing.T) {
	ref := &AccountRef{}
	observedAt := time.Now().Add(-usageStatusLastGoodTTL - time.Minute)
	live := AccountUsageStatus{
		AccountStatus:  AccountStatus{ID: "claude@example.com", Provider: accounts.ProviderClaude},
		UsageFresh:     true,
		UsageFetchedAt: observedAt,
		Windows: []accounts.UsageWindow{{
			Name: "7d", UsedPercent: 10, LimitWindowSeconds: int64((7 * 24 * time.Hour) / time.Second),
		}},
	}
	ref.mergeUsageStatusesLocked([]AccountUsageStatus{live}, ref.usageStatusEpoch)

	// A later failed sweep has no windows of its own. If the snapshot age were
	// measured from the merge time instead of the provider observation, this
	// would incorrectly resurrect the old quota.
	stale := live
	stale.UsageFresh = false
	stale.Windows = nil
	got := ref.mergeUsageStatusesLocked([]AccountUsageStatus{stale}, ref.usageStatusEpoch)
	if len(got) != 1 || len(got[0].Windows) != 0 {
		t.Fatalf("expired last-good quota was restored: %+v", got)
	}
}

func TestMergeUsageStatusesKeepsFreshAccountWindowsWhenSupplementalIsStale(t *testing.T) {
	ref := &AccountRef{}
	old := AccountUsageStatus{
		AccountStatus:  AccountStatus{ID: "cheerleader", Provider: accounts.ProviderClaude},
		UsageFresh:     true,
		UsageFetchedAt: time.Now().Add(-time.Minute),
		Windows: []accounts.UsageWindow{
			{Name: "5h", UsedPercent: 100, LimitWindowSeconds: int64(5 * time.Hour / time.Second)},
			{Name: "7d", UsedPercent: 26, LimitWindowSeconds: int64(7 * 24 * time.Hour / time.Second)},
		},
	}
	ref.mergeUsageStatusesLocked([]AccountUsageStatus{old}, ref.usageStatusEpoch)

	now := time.Now()
	live := AccountUsageStatus{
		AccountStatus:         AccountStatus{ID: "cheerleader", Provider: accounts.ProviderClaude},
		AccountWideUsageFresh: true,
		UsageFetchedAt:        now,
		Windows: []accounts.UsageWindow{
			{Name: "5h", UsedPercent: 0, LimitWindowSeconds: int64(5 * time.Hour / time.Second)},
			{Name: "7d", UsedPercent: 0, LimitWindowSeconds: int64(7 * 24 * time.Hour / time.Second)},
			{Name: "oauth-apps-weekly", Feature: models.Fable, UsedPercent: 0, LimitWindowSeconds: int64(7 * 24 * time.Hour / time.Second)},
		},
	}
	got := ref.mergeUsageStatusesLocked([]AccountUsageStatus{live}, ref.usageStatusEpoch)
	if len(got) != 1 || got[0].Windows[0].UsedPercent != 0 || got[0].Windows[1].UsedPercent != 0 {
		t.Fatalf("fresh account windows were replaced by stale snapshot: %+v", got)
	}

	fallback := live
	fallback.AccountWideUsageFresh = false
	fallback.Windows = nil
	fallback.UsageFetchedAt = time.Time{}
	fallback.UsageFresh = false
	got = ref.mergeUsageStatusesLocked([]AccountUsageStatus{fallback}, ref.usageStatusEpoch)
	if len(got) != 1 || len(got[0].Windows) < 2 || got[0].Windows[0].UsedPercent != 0 {
		t.Fatalf("fresh account windows were not retained as fallback: %+v", got)
	}
}

func TestMergeUsageStatusesClassifiesPlain429AsTransientThrottle(t *testing.T) {
	ref := &AccountRef{}
	rows := ref.mergeUsageStatusesLocked([]AccountUsageStatus{{
		AccountStatus: AccountStatus{
			ID: "claude@example.com", Provider: accounts.ProviderClaude,
			Error: "usage fetch failed: 429 Too Many Requests",
		},
	}}, ref.usageStatusEpoch)
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want one row", rows)
	}
	if rows[0].Error != "" || rows[0].QuotaStatus != "" || !rows[0].UsageThrottled {
		t.Fatalf("plain 429 classification = %+v, want transient throttled status", rows[0])
	}

	authRows := ref.mergeUsageStatusesLocked([]AccountUsageStatus{{
		AccountStatus: AccountStatus{
			ID: "claude@example.com", Provider: accounts.ProviderClaude,
			Error: "usage fetch failed: 401 Unauthorized",
		},
	}}, ref.usageStatusEpoch)
	if authRows[0].Error == "" || authRows[0].QuotaStatus == "throttled" {
		t.Fatalf("401 classification = %+v, want authentication error", authRows[0])
	}
}

func TestInvalidatedUsageSweepCannotReviveLastGoodQuota(t *testing.T) {
	ref := &AccountRef{}
	oldEpoch := ref.usageStatusEpoch
	old := AccountUsageStatus{
		AccountStatus:  AccountStatus{ID: "same-account", Provider: accounts.ProviderClaude},
		UsageFresh:     true,
		UsageFetchedAt: time.Now(),
		Windows: []accounts.UsageWindow{{
			Name: "7d", UsedPercent: 20,
		}},
	}
	// A newer refresh invalidates an in-flight sweep before it completes.
	ref.InvalidateUsageStatusCache()
	_ = ref.mergeUsageStatusesLocked([]AccountUsageStatus{old}, oldEpoch)
	if len(ref.lastGoodUsage) != 0 || len(ref.usageStatusCache) != 0 {
		t.Fatal("invalidated sweep published outdated quota history")
	}
	failed := old
	failed.Windows = nil
	failed.UsageFresh = false
	got := ref.mergeUsageStatusesLocked([]AccountUsageStatus{failed}, ref.usageStatusEpoch)
	if len(got) != 1 || len(got[0].Windows) != 0 {
		t.Fatalf("new sweep inherited superseded credential's quota: %+v", got)
	}
}

package proxy

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// passiveClaudeAccount returns a minimal OAuth account for response evidence tests.
func passiveClaudeAccount(token, version string) accounts.Account {
	return accounts.Account{
		ID:                "claude-test",
		Provider:          accounts.ProviderClaude,
		AuthMode:          accounts.AuthModeOAuth,
		Token:             token,
		CredentialVersion: version,
	}
}

// passiveClaudeHeader builds one model quota header family for a test response.
func passiveClaudeHeader(prefix, utilization string) http.Header {
	h := make(http.Header)
	h.Set("anthropic-ratelimit-unified-"+prefix+"-utilization", utilization)
	h.Set("anthropic-ratelimit-unified-"+prefix+"-status", "allowed")
	h.Set("anthropic-ratelimit-unified-"+prefix+"-reset", strconv.FormatInt(time.Now().Add(72*time.Hour).Unix(), 10))
	return h
}

// passiveClaudeAccountQuotaHeaders builds a response carrying both account
// quota windows and the Fable model bucket.
func passiveClaudeAccountQuotaHeaders() http.Header {
	h := passiveClaudeHeader("7d_oi", "0.4")
	h.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "1")
	h.Set("Anthropic-Ratelimit-Unified-5h-Status", "allowed")
	h.Set("Anthropic-Ratelimit-Unified-5h-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
	h.Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.2")
	h.Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed")
	h.Set("Anthropic-Ratelimit-Unified-7d-Reset", strconv.FormatInt(time.Now().Add(72*time.Hour).Unix(), 10))
	return h
}

// findFeatureWindow locates a model-specific quota bucket in observed windows.
func findFeatureWindow(windows []accounts.UsageWindow, feature string) (accounts.UsageWindow, bool) {
	for _, window := range windows {
		if window.Feature == feature {
			return window, true
		}
	}
	return accounts.UsageWindow{}, false
}

type partialSupplementalTransport struct {
	usageCalls int
	fableCalls int
}

// RoundTrip serves the primary usage endpoint and a partial model probe.
func (t *partialSupplementalTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	switch req.URL.Path {
	case "/api/oauth/usage":
		t.usageCalls++
		return claudeUsageOK(), nil
	case "/v1/messages":
		t.fableCalls++
		header := passiveClaudeHeader("7d_oi", "0.4")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(`{"type":"message"}`)),
		}, nil
	default:
		return nil, fmt.Errorf("unexpected Claude quota path %s", req.URL.Path)
	}
}

func TestPassiveOpusEvidenceStillProbesMissingFableQuota(t *testing.T) {
	account := passiveClaudeAccount("access-token", "grant-v1")
	ref := &AccountRef{accounts: []accounts.Account{account}}
	ref.observeClaudeQuotaHeaders(account, passiveClaudeHeader("7d_opus", "0.6"), time.Now())
	transport := &partialSupplementalTransport{}
	windows, fresh, err := ref.FetchUsageWindowsCached(context.Background(), &http.Client{Transport: transport}, account)
	if err != nil || !fresh {
		t.Fatalf("quota fetch failed: fresh=%t err=%v", fresh, err)
	}
	if transport.usageCalls != 1 || transport.fableCalls != 1 {
		t.Fatalf("quota calls = usage %d fable %d, want one of each", transport.usageCalls, transport.fableCalls)
	}
	opus, ok := findFeatureWindow(windows, agentclaude.OpusFeature)
	if !ok || opus.UsedPercent != 60 {
		t.Fatalf("passive Opus evidence was lost: %+v", windows)
	}
	fable, ok := findFeatureWindow(windows, agentclaude.FableFeature)
	if !ok || fable.UsedPercent != 40 {
		t.Fatalf("Fable probe evidence missing: %+v", windows)
	}
}

// What answers told of a login does not count for the one that took its place, also
// where both have the same access token, and not when such an answer comes late.
func TestPassiveClaudeReplyCannotPoisonReauthenticatedProfile(t *testing.T) {
	for _, token := range []string{"another-token", "token"} {
		old, current := passiveClaudeAccount("token", "grant-v1"), passiveClaudeAccount(token, "grant-v2")
		ref := &AccountRef{accounts: []accounts.Account{old}}
		ref.observeClaudeQuotaHeaders(old, passiveClaudeHeader("7d_oi", "0.9"), time.Now().Add(-time.Second))
		ref.replace(current)
		ref.observeClaudeQuotaHeaders(old, passiveClaudeHeader("7d_oi", "0.9"), time.Now())
		if windows, ok := ref.cachedClaudeSupplemental(current, time.Now()); ok {
			t.Errorf("%s: the new login has the old one's limits: %+v", token, windows)
		}
		ref.observeClaudeQuotaHeaders(current, passiveClaudeHeader("7d_oi", "0.4"), time.Now())
		windows, _ := ref.cachedClaudeSupplemental(current, time.Now())
		if fable, ok := findFeatureWindow(windows, agentclaude.FableFeature); !ok || fable.UsedPercent != 40 {
			t.Errorf("%s: the new login's own limits read %+v", token, windows)
		}
	}
}

// The answers of an account tell its limits, each a part of them and in any order:
// the newest request counts for each limit, and the whole is as old as its oldest
// part, from when the answer came and not from when its turn began.
func TestWhatTheAnswersOfAnAccountTellOfItsLimits(t *testing.T) {
	fiveHours := func(used string) http.Header {
		h := passiveClaudeHeader("5h", used)
		h.Set("Anthropic-Ratelimit-Unified-5h-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
		return h
	}
	type answer struct {
		header http.Header
		asked  time.Duration // ago
	}
	const fable, opus = agentclaude.FableFeature, agentclaude.OpusFeature
	for _, row := range []struct {
		name    string
		answers []answer
		want    map[string]float64
	}{
		{"an older one comes last", []answer{{passiveClaudeHeader("7d_oi", "0.8"), time.Second}, {passiveClaudeHeader("7d_oi", "0.1"), 2 * time.Second}}, map[string]float64{fable: 80}},
		{"one names five hours alone", []answer{{passiveClaudeAccountQuotaHeaders(), 2 * time.Second}, {fiveHours("0.7"), time.Second}, {fiveHours("0.1"), 2 * time.Second}},
			map[string]float64{"5h": 70, "7d": 20, fable: 40}},
		{"each names another model", []answer{{passiveClaudeHeader("7d_opus", "0.6"), 2 * time.Minute}, {passiveClaudeHeader("7d_oi", "0.4"), time.Minute}}, map[string]float64{opus: 60, fable: 40}},
		{"its turn took twenty minutes", []answer{{passiveClaudeHeader("7d_oi", "0.4"), 20 * time.Minute}}, map[string]float64{fable: 40}},
		{"one says that a limit is used up, and not until when", []answer{{passiveClaudeHeader("7d_oi", "0.4"), time.Second}, {http.Header{"Anthropic-Ratelimit-Unified-7d_oi-Status": {"rejected"}}, 0}}, map[string]float64{}},
	} {
		account := passiveClaudeAccount("token", "grant-v1")
		ref := &AccountRef{accounts: []accounts.Account{account}}
		var first, last time.Time
		for i, a := range row.answers {
			ref.observeClaudeQuotaHeaders(account, a.header, time.Now().Add(-a.asked))
			if _, last, _ = ref.cachedClaudeSupplementalWithObservation(account, time.Now()); i == 0 {
				first = last
			}
		}
		models, _ := ref.cachedClaudeSupplemental(account, time.Now())
		got := map[string]float64{}
		for _, window := range append(models, ref.usageWindows[account.ID+"\x00"+string(account.Provider)].windows...) {
			got[cmp.Or(window.Feature, window.Name)] = window.UsedPercent
		}
		if !maps.Equal(got, row.want) {
			t.Errorf("%s: %v, want %v", row.name, got, row.want)
		}
		if len(row.want) > 0 && (last.After(first) || time.Since(last) > time.Minute) {
			t.Errorf("%s: the reading is of %s, and its oldest part came at %s", row.name, last, first)
		}
	}
}

// TestAnswersRenewAReadingThatNamesPaidUsage: headers never carry paid usage, so
// a reading that names it once stayed as old as the last usage read.
func TestAnswersRenewAReadingThatNamesPaidUsage(t *testing.T) {
	account := passiveClaudeAccount("token", "grant-v1")
	read := time.Now().Add(-20 * time.Minute)
	fiveHour := passiveClaudeHeader("5h", "0.7")
	fiveHour.Set("Anthropic-Ratelimit-Unified-5h-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
	for _, c := range []struct {
		answer  string
		headers http.Header
		renewed bool
	}{
		{"every meter", passiveClaudeAccountQuotaHeaders(), true},
		{"the 5h meter alone", fiveHour, false},
	} {
		ref := &AccountRef{accounts: []accounts.Account{account}, usageWindows: map[string]usageWindowsEntry{
			account.ID + "\x00" + string(account.Provider): {at: read, credentialKey: usageWindowsCredentialKey(account), windows: []accounts.UsageWindow{
				{Name: "5h", UsedPercent: 1, ResetAt: time.Now().Add(time.Hour)},
				{Name: "7d", UsedPercent: 1, ResetAt: time.Now().Add(72 * time.Hour)},
				{Name: "extra", UsedPercent: 3, ExtraUsage: &accounts.ExtraUsageInfo{}},
			}},
		}}
		ref.observeClaudeQuotaHeaders(account, c.headers, time.Now().Add(-time.Second))
		entry := ref.usageWindows[account.ID+"\x00"+string(account.Provider)]
		if renewed := entry.at.After(read); renewed != c.renewed {
			t.Errorf("an answer with %s: renewed %t, want %t", c.answer, renewed, c.renewed)
		}
		if len(entry.windows) != 3 {
			t.Errorf("an answer with %s left %d windows, want all 3", c.answer, len(entry.windows))
		}
	}
}

// TestABusyAccountsPageIsReadForItsReset: the answers of an account in use keep
// its meters fresh, and only its usage page has its saved reset. The page was
// never read again then, so the reset was unknown for as long as the account was
// busy. When the page is refused, the meters stay as fresh as the answers.
func TestABusyAccountsPageIsReadForItsReset(t *testing.T) {
	account := passiveClaudeAccount("token", "grant-v1")
	ref := &AccountRef{accounts: []accounts.Account{account}}
	pages, refused := 0, false
	client := &http.Client{Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/oauth/usage" {
			t.Errorf("a request to %s", r.URL.Path)
		}
		pages++
		status, body := http.StatusOK, fmt.Sprintf(`{"five_hour":{"utilization":1,"resets_at":%q},"seven_day":{"utilization":1,"resets_at":%q},`+
			`"seven_day_oauth_apps":{"utilization":1,"resets_at":%[2]q},"extra_usage":{"is_enabled":true,"utilization":3},"cedar_ember":%s}`,
			time.Now().Add(time.Hour).UTC().Format(time.RFC3339), time.Now().Add(72*time.Hour).UTC().Format(time.RFC3339),
			resetBlock(true, true, false, false, 1, time.Now().Add(48*time.Hour)))
		if refused {
			status, body = http.StatusTooManyRequests, `{}`
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": {"900"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	key := account.ID + "\x00" + string(account.Provider)
	// Three minutes in which the account answers turns all the time.
	busy := func() {
		ref.usageWindowsMu.Lock()
		entry := ref.usageWindows[key]
		entry.at, entry.orderAt = entry.at.Add(-3*time.Minute), time.Time{}
		entry.pageTried = entry.pageTried.Add(-3 * time.Minute)
		ref.usageWindows[key] = entry
		fable := ref.claudeSupplemental[claudeSupplementalCacheKey(account)]
		fable.at, fable.requestStarted = fable.at.Add(-3*time.Minute), time.Time{}
		ref.claudeSupplemental[claudeSupplementalCacheKey(account)] = fable
		ref.usageWindowsMu.Unlock()
		if _, ok, _, _ := ref.observeClaudeQuotaHeaders(account, passiveClaudeAccountQuotaHeaders(), time.Now().Add(-time.Second)); !ok {
			t.Fatal("calibration: the answer's headers were not taken")
		}
	}
	read := func(when string, wantPages int, wantWeek float64) {
		t.Helper()
		got := ref.readUsageWindowsCached(t.Context(), client, account)
		if got.err != nil || !got.fresh {
			t.Errorf("%s: fresh %t, error %v, want fresh figures", when, got.fresh, got.err)
		}
		if pages != wantPages {
			t.Errorf("%s: the page was read %d times, want %d", when, pages, wantPages)
		}
		if ref.usageReadReset(account, false) == nil {
			t.Errorf("%s: the reset is not known", when)
		}
		for _, w := range got.windows {
			if w.Name == "7d" && w.UsedPercent != wantWeek {
				t.Errorf("%s: the week reads %v%%, want %v%%", when, w.UsedPercent, wantWeek)
			}
		}
	}
	read("at first", 1, 1)
	read("at once again", 1, 1)
	busy()
	read("after three busy minutes", 2, 1)
	busy()
	refused = true
	read("when the page is refused", 3, 20)
	read("while it is refused", 3, 20)
}

// TestRealClaudeProxyResponseSeedsLaterModelQuotaCache verifies that a real
// response updates reset scheduling and suppresses redundant quota polling.
func TestRealClaudeProxyResponseSeedsLaterModelQuotaCache(t *testing.T) {
	account := passiveClaudeAccount("real-response-token", "grant-v1")
	ref := &AccountRef{accounts: []accounts.Account{account}, store: accounts.CodexStore{Dir: t.TempDir()}}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		for key, values := range passiveClaudeAccountQuotaHeaders() {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_real","type":"message"}`)
	}))
	defer provider.Close()
	upstream, err := url.Parse(provider.URL)
	if err != nil {
		t.Fatal(err)
	}
	sessionStore, err := session.NewStore(t.TempDir() + "/sessions.json")
	if err != nil {
		t.Fatal(err)
	}
	s := Server{
		AccountRef:     ref,
		Sessions:       sessionStore,
		ClaudeUpstream: upstream,
		SchedulerRef:   selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
		UsageScoreTTL:  0,
		MaxBodyBytes:   1 << 20,
		RefreshAccountFn: func(_ context.Context, candidate accounts.Account) (accounts.Account, error) {
			return candidate, nil
		},
	}
	req := requestFromHere(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-4-8","messages":[]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Subrouter-Agent", "claude")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("routed Claude reply status=%d body=%s", rec.Code, rec.Body.String())
	}
	if observed, ok := ref.cachedClaudeSupplemental(account, time.Now()); !ok {
		t.Fatal("real upstream response did not seed supplementary quota")
	} else if fable, ok := findFeatureWindow(observed, agentclaude.FableFeature); !ok || fable.UsedPercent != 40 {
		t.Fatalf("incorrect passive quota evidence: %+v", observed)
	}
	score := s.SchedulerRef.RefreshSeed().ScoreFor(accounts.ProviderClaude, account.ID)
	if score.Headroom != 0 || score.ExhaustedResetAt.Before(time.Now().Add(59*time.Minute)) {
		t.Fatalf("response quota did not publish the one-hour account reset: %+v", score)
	}
	transport := &countingTransport{responses: claudeUsageOK}
	windows, _, err := ref.FetchUsageWindowsCached(context.Background(), &http.Client{Transport: transport}, account)
	if err != nil || len(windows) == 0 || transport.calls != 0 {
		t.Fatalf("real response did not prevent quota polling: windows=%+v calls=%d err=%v", windows, transport.calls, err)
	}
	if fable, ok := findFeatureWindow(windows, agentclaude.FableFeature); !ok || fable.UsedPercent != 40 {
		t.Fatalf("real response did not retain model quota alongside account windows: %+v", windows)
	}
	var account7d bool
	for _, window := range windows {
		if window.Feature == "" && window.LimitWindowSeconds == 7*24*60*60 && window.UsedPercent == 20 {
			account7d = true
			break
		}
	}
	if !account7d {
		t.Fatalf("real response did not retain the account-wide 7d quota window: %+v", windows)
	}
	for range 3 {
		if _, scored := s.scoreAccounts(context.Background(), []accounts.Account{account}); scored != 0 {
			t.Fatalf("future account reset triggered a quota poll on repeated score refresh: scored=%d", scored)
		}
	}
	if transport.calls != 0 {
		t.Fatalf("future reset triggered %d provider quota calls", transport.calls)
	}
}

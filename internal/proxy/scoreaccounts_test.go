package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// Regression: a usage-score refresh must never demote a healthy account to
// exhausted using stale data. The upstream usage endpoint rate-limits under
// load, so the per-request re-score read stale "last good" cooked windows and
// overwrote the scheduler's healthy scores with zeros, after which the router
// routed traffic to dead accounts. scoreAccounts must preserve the last known
// score when it cannot fetch FRESH usage.
func TestScoreAccountsPreservesHealthyScoreWhenUsageIsStale(t *testing.T) {
	transport := &usageRoundTripper{responses: []*http.Response{usage429Response()}}
	ref := cacheTestAccountRef(t, transport)
	account := accounts.Account{ID: "claude@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok"}

	// Seed a STALE, cooked last-known-good usage entry so the live (rate-limited
	// 429) fetch falls back to it and reports fresh=false.
	key := account.ID + "\x00" + string(account.Provider)
	ref.usageWindowsMu.Lock()
	if ref.usageWindows == nil {
		ref.usageWindows = map[string]usageWindowsEntry{}
	}
	ref.usageWindows[key] = usageWindowsEntry{
		windows: []accounts.UsageWindow{{Name: "5h", UsedPercent: 100, LimitWindowSeconds: 5 * 60 * 60}},
		at:      time.Now().Add(-usageWindowsTTL - time.Minute),
	}
	ref.usageWindowsMu.Unlock()

	server := Server{
		AccountRef: ref,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "claude@example.com", Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1},
		})),
	}

	scores, scored := server.scoreAccounts(context.Background(), []accounts.Account{account})
	if scored != 0 {
		t.Fatalf("scored = %d, want 0 (stale usage must not count as a fresh score)", scored)
	}
	if len(scores) != 1 {
		t.Fatalf("scores = %d, want 1", len(scores))
	}
	if scores[0].Headroom <= 0 || scores[0].ShortHeadroom <= 0 {
		t.Fatalf("healthy account clobbered to exhausted by stale usage: %+v", scores[0])
	}
}

func TestScoreFromUsageWindowsClearsExpiredQuotaReset(t *testing.T) {
	score := scoreFromUsageWindows(accounts.ProviderClaude, "claude@example.com", []accounts.UsageWindow{{
		Name: "7d", UsedPercent: 100, LimitWindowSeconds: 7 * 24 * 60 * 60,
		ResetAt: time.Now().Add(-time.Minute),
	}})
	if score.Headroom <= 0 || scoreWeeklyCooked(score, time.Now()) {
		t.Fatalf("expired quota reset stayed cooked: %+v", score)
	}
}

func TestScoreAccountsTreatsAuthOnlyOAuthRefreshAsAuthEvidenceOnly(t *testing.T) {
	account := accounts.Account{
		ID: "grok", Provider: accounts.ProviderGrok,
		AuthMode: accounts.AuthModeOAuth, Token: "access",
	}
	source := &stubOAuthSource{
		provider:  accounts.ProviderGrok,
		listed:    []accounts.Account{account},
		refreshed: accounts.Account{ID: account.ID, Provider: account.Provider, AuthMode: account.AuthMode, Token: "fresh"},
	}
	networkCalls := 0
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		networkCalls++
		return nil, errors.New("unexpected quota request")
	})}
	ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, []accounts.Account{account}, client)
	ref.oauthSources = []OAuthAccountSource{source}
	server := Server{
		AccountRef: ref,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{{
			AccountID: account.ID, Provider: account.Provider, Headroom: 0.63, ShortHeadroom: 0.61,
		}})),
	}

	scores, scored := server.scoreAccounts(t.Context(), []accounts.Account{account})
	if source.refreshCalls != 1 {
		t.Fatalf("refresh calls = %d, want one auth check", source.refreshCalls)
	}
	if networkCalls != 0 {
		t.Fatalf("unsupported quota endpoint was polled %d time(s)", networkCalls)
	}
	if scored != 0 || len(scores) != 1 || scores[0].Headroom != 0.63 || scores[0].ShortHeadroom != 0.61 || scores[0].Fresh {
		t.Fatalf("auth-only routing score = %+v, scored=%d", scores, scored)
	}
}

func TestAuthOnlyOAuthRefreshPreservesRequestTimeExhaustion(t *testing.T) {
	account := accounts.Account{
		ID: "grok", Provider: accounts.ProviderGrok,
		AuthMode: accounts.AuthModeOAuth, Token: "access",
	}
	source := &stubOAuthSource{
		provider:  accounts.ProviderGrok,
		listed:    []accounts.Account{account},
		refreshed: accounts.Account{ID: account.ID, Provider: account.Provider, AuthMode: account.AuthMode, Token: "fresh"},
	}
	ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, []accounts.Account{account}, nil)
	ref.oauthSources = []OAuthAccountSource{source}
	schedulerRef := selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{{
		AccountID: account.ID, Provider: account.Provider, Headroom: 1, ShortHeadroom: 1,
	}}))
	_, generation, revision := ref.CredentialSnapshot()
	schedulerRef.AdvanceAccountGenerationWithAccounts(generation, revision, SchedulerAccounts([]accounts.Account{account}))
	schedulerRef.MarkExhaustedUntil(account.Provider, account.ID, "", time.Now().Add(time.Hour))
	server := Server{AccountRef: ref, SchedulerRef: schedulerRef, UsageScoreTTL: time.Nanosecond}

	server.refreshUsageScoresIfStale(t.Context())
	if source.refreshCalls != 1 {
		t.Fatalf("refresh calls = %d, want one auth-only refresh", source.refreshCalls)
	}
	if !schedulerRef.Get().Exhausted(account.Provider, account.ID) {
		t.Fatal("auth-only token refresh cleared request-time quota exhaustion")
	}
}

// Regression: request-time exhaustion is an expiring overlay, not measured
// usage. If a refresh seeds its carried-forward score from that overlay and the
// mark expires before the refresh is published, the zero is stranded in the base scheduler
// with no expiry. Simulate that ordering deterministically: score while marked,
// prune the mark, then publish the stale refresh result.
func TestScoreAccountsDoesNotBakeExpiringExhaustionOverlay(t *testing.T) {
	transport := &usageRoundTripper{responses: []*http.Response{usage429Response()}}
	accountRef := cacheTestAccountRef(t, transport)
	acct := accounts.Account{ID: "claude@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok"}
	key := acct.ID + "\x00" + string(acct.Provider)
	accountRef.usageWindowsMu.Lock()
	accountRef.usageWindows = map[string]usageWindowsEntry{
		key: {
			windows: []accounts.UsageWindow{{Name: "5h", UsedPercent: 100, LimitWindowSeconds: 5 * 60 * 60}},
			at:      time.Now().Add(-usageWindowsTTL - time.Minute),
		},
	}
	accountRef.usageWindowsMu.Unlock()

	ref := selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{{
		AccountID: acct.ID, Provider: acct.Provider, Headroom: 0.75, ShortHeadroom: 0.75,
	}}))
	ref.MarkExhaustedUntil(acct.Provider, acct.ID, "", time.Now().Add(time.Hour))
	server := Server{AccountRef: accountRef, SchedulerRef: ref}

	scores, scored := server.scoreAccounts(context.Background(), []accounts.Account{acct})
	if scored != 0 {
		t.Fatalf("scored = %d, want stale carried-forward score", scored)
	}
	if scores[0].Headroom != 0.75 || scores[0].ShortHeadroom != 0.75 {
		t.Fatalf("refresh seed included temporary exhaustion overlay: %+v", scores[0])
	}

	// Deterministically model the original mark expiring while scoring was in
	// flight, before the resulting scheduler is published.
	ref.MarkExhaustedUntil(acct.Provider, acct.ID, "", time.Now().Add(-time.Second))
	_ = ref.Get() // prune the lapsed mark
	ref.SetUpdatedAt(time.Time{})
	if !ref.BeginRefreshIfStaleForAccountGeneration(time.Minute, 0) {
		t.Fatal("refresh did not begin")
	}
	if !ref.FinishRefreshForAccountGeneration(selectacct.NewScheduler(scores), true, 0) {
		t.Fatal("refresh was not published")
	}
	got := ref.Get().ScoreFor(acct.Provider, acct.ID)
	if got.Headroom != 0.75 || got.ShortHeadroom != 0.75 || ref.Get().Exhausted(acct.Provider, acct.ID) {
		t.Fatalf("expired overlay was baked into scheduler base: %+v", got)
	}
}

// Regression: an account whose refresh token is dead (invalid_grant) only
// recovers via human re-auth, so probing it again costs a doomed round trip on
// a path that fronts proxy requests. With a fully expired Claude pool that made
// every scoring sweep pay N dead round trips and `sr` stopped responding.
// scoreAccounts must zero a known-dead account without any network call.
func TestScoreAccountsSkipsKnownDeadCredentialWithoutNetwork(t *testing.T) {
	transport := &usageRoundTripper{responses: []*http.Response{usageOKResponse()}}
	ref := cacheTestAccountRef(t, transport)
	account := accounts.Account{ID: "claude@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok"}

	ref.noteCredResult(account, errors.New(`Claude OAuth refresh failed: 400 Bad Request: {"error": "invalid_grant"}`))

	server := Server{
		AccountRef: ref,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "claude@example.com", Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1},
		})),
	}

	scores, scored := server.scoreAccounts(context.Background(), []accounts.Account{account})
	if transport.calls != 0 {
		t.Fatalf("transport.calls = %d, want 0 (a dead credential must not be re-probed)", transport.calls)
	}
	if scored != 0 {
		t.Fatalf("scored = %d, want 0", scored)
	}
	if len(scores) != 1 {
		t.Fatalf("scores = %d, want 1", len(scores))
	}
	if scores[0].Headroom != 0 || scores[0].ShortHeadroom != 0 {
		t.Fatalf("dead credential must be zeroed out of routing: %+v", scores[0])
	}
}

// store-states-18 (PATCHES §136): a Codex record the serving store refuses to
// refresh kept serve's optimistic start score through its first sweep. The
// sweep zeroed a refresh error only when its text read like an auth failure,
// and the isolation gate's and the host claim's refusals ("not proven
// isolated", "claimed by host") read like none, so only the second sweep's
// known-dead skip scored the record out, and until then new sessions could be
// placed on an account that cannot serve.
func TestScoreAccountsScoresOutARecordTheServingStoreRefusesOnTheFirstSweep(t *testing.T) {
	const email = "refused@example.com"
	for _, tc := range []struct {
		name string
		// before shapes the record and its machine before it is saved; after
		// runs once it is saved, just before the sweep.
		before func(t *testing.T, stored *accounts.StoredCodexAccount)
		after  func(t *testing.T)
	}{
		{name: "your own Codex login, imported into the pool", before: func(_ *testing.T, stored *accounts.StoredCodexAccount) {
			stored.OAuthCredentialOrigin = accounts.CodexOAuthOriginInteractiveImport
		}},
		{name: "a record stored before isolated logins", before: func(_ *testing.T, stored *accounts.StoredCodexAccount) {
			stored.OAuthCredentialOrigin = ""
		}},
		{name: "an isolated login whose chain is your own Codex login's", before: func(t *testing.T, stored *accounts.StoredCodexAccount) {
			if err := accounts.WriteActiveCodexAuth(stored.Auth); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "an expiring login another host claims", before: func(t *testing.T, stored *accounts.StoredCodexAccount) {
			stored.Auth.Tokens.AccessToken = proxyTestCodexJWT(email, "expiring-access", time.Now().Add(-time.Minute))
			t.Setenv(accounts.HostIDEnv, "other-box")
		}, after: func(t *testing.T) {
			t.Setenv(accounts.HostIDEnv, "box")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
			stored := proxyStoredOAuthAccount(email, "refused", time.Now().Add(8*24*time.Hour))
			tc.before(t, &stored)
			store := accounts.CodexStore{Dir: t.TempDir(), DisableActiveAuthSync: true, RequireIsolatedOAuth: true}
			if err := store.SaveStored(stored); err != nil {
				t.Fatal(err)
			}
			if tc.after != nil {
				tc.after(t)
			}
			pool := storedPoolAccounts(t, store)
			openAICalls := 0
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				openAICalls++
				return nil, errors.New("unexpected OpenAI request " + req.URL.String())
			})}
			server := Server{
				AccountRef: NewAccountRef(store, pool, client),
				// serve's start score for every Codex account (fallbackScores).
				SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
					{AccountID: pool[0].ID, Provider: accounts.ProviderCodex, Headroom: 1, ShortHeadroom: 1},
				})),
			}

			scores, scored := server.ScoreOAuthAccounts(t.Context(), pool)
			if openAICalls != 0 {
				t.Fatalf("the sweep sent %d request(s) to OpenAI for a record its store refuses", openAICalls)
			}
			if scored != 0 || len(scores) != 1 {
				t.Fatalf("scores = %+v, scored = %d, want the one record scored out", scores, scored)
			}
			if scores[0].Headroom != 0 || scores[0].ShortHeadroom != 0 {
				t.Fatalf("after the first sweep the refused record has headroom %v and short headroom %v, want 0 and 0",
					scores[0].Headroom, scores[0].ShortHeadroom)
			}
		})
	}
}

// A re-authed account must rejoin routing immediately rather than waiting out
// the fast-fail TTL, so any non-terminal result clears the remembered failure.
func TestNoteCredResultClearsRememberedFailure(t *testing.T) {
	ref := &AccountRef{}
	account := accounts.Account{Provider: accounts.ProviderClaude, ID: "claude@example.com", Token: "credential"}

	ref.noteCredResult(account, errors.New("unreadable credential"))
	if _, dead := ref.terminalCredFailure(account); !dead {
		t.Fatal("terminal credential error was not remembered")
	}

	ref.noteCredResult(account, nil)
	if _, dead := ref.terminalCredFailure(account); dead {
		t.Fatal("a successful credential check must clear a bounded remembered failure")
	}

	// A transient error is not a credential verdict and must not re-arm it.
	ref.noteCredResult(account, context.DeadlineExceeded)
	if _, dead := ref.terminalCredFailure(account); dead {
		t.Fatal("a timeout must not be treated as a dead credential")
	}
}

// Regression: a Codex account and a Claude account routinely share the same ID
// (a Codex email equals a Claude profile name). Mutating the account list
// (refresh/replace) must match provider too, or one provider's update silently
// overwrites the other's entry, dropping it from selection. This is exactly
// what hid the best Codex accounts (e.g. aziz@cmux.com) behind their Claude
// namesakes so Codex never routed to them.
func TestAccountRefReplaceDoesNotClobberAcrossProviders(t *testing.T) {
	ref := &AccountRef{
		accounts: []accounts.Account{
			{ID: "shared@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "codex-tok"},
			{ID: "shared@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "claude-tok"},
		},
	}

	// A Claude-side refresh must update only the Claude entry.
	ref.replace(accounts.Account{ID: "shared@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "claude-tok-2"})

	all := ref.All()
	var codex, claude *accounts.Account
	for i := range all {
		switch all[i].Provider {
		case accounts.ProviderCodex:
			codex = &all[i]
		case accounts.ProviderClaude:
			claude = &all[i]
		}
	}
	if codex == nil {
		t.Fatal("Codex account was clobbered by a same-ID Claude replace")
	}
	if codex.Token != "codex-tok" {
		t.Fatalf("Codex token = %q, want untouched codex-tok", codex.Token)
	}
	if claude == nil || claude.Token != "claude-tok-2" {
		t.Fatalf("Claude entry not updated: %+v", claude)
	}
}

// authRecordingRoundTripper wraps usageRoundTripper and records the bearer
// token of every request, so a test can prove WHICH credential a sweep used.
type authRecordingRoundTripper struct {
	inner usageRoundTripper
	auths []string
}

func (a *authRecordingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	a.auths = append(a.auths, req.Header.Get("Authorization"))
	return a.inner.RoundTrip(req)
}

// The provider-blindness regression behind the pool-wide 503s. The retired
// codex-shaped sweep in cmd/subrouter fetched every account's usage from the
// Codex endpoint with whatever token the account struct was carrying, so every
// Claude account 401'd on every sweep and scored headroom=0 forever; the
// scheduler ran blind and serially burned accounts into provider rate limits.
// The sweep must (1) route a Claude account's usage fetch through the Claude
// path and (2) present the CURRENT stored credential, not the possibly
// boot-stale token on the in-memory account struct.
func TestScoreOAuthAccountsUsesTheStoredClaudeCredential(t *testing.T) {
	transport := &authRecordingRoundTripper{inner: usageRoundTripper{responses: []*http.Response{
		// seven_day_oauth_apps present, so the Fable probe never fires and the
		// single recorded request is the usage fetch itself.
		{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
			`{"five_hour":{"utilization":20.0,"resets_at":"2030-01-01T00:00:00+00:00"},` +
				`"seven_day":{"utilization":5.0,"resets_at":"2030-01-02T00:00:00+00:00"},` +
				`"seven_day_oauth_apps":{"utilization":1.0,"resets_at":"2030-01-02T00:00:00+00:00"}}`)), Header: http.Header{}},
	}}}
	ref := cacheTestAccountRef(t, transport)

	server := Server{
		AccountRef: ref,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(
			[]selectacct.Score{},
		)),
	}

	// The account list a long-running daemon holds: same identity as the
	// stored profile, but a token snapshot from boot that has since rotated.
	account := accounts.Account{
		ID:       "claude@example.com",
		Provider: accounts.ProviderClaude,
		AuthMode: accounts.AuthModeOAuth,
		Token:    "boot-stale-token",
	}

	scores, scored := server.ScoreOAuthAccounts(context.Background(), []accounts.Account{account})
	if scored != 1 {
		t.Fatalf("scored = %d, want 1 (claude account must be scorable)", scored)
	}
	if len(scores) != 1 {
		t.Fatalf("scores = %d, want 1", len(scores))
	}
	if !scores[0].Fresh {
		t.Fatal("score not marked fresh despite a 200 usage fetch")
	}
	if scores[0].Headroom <= 0 {
		t.Fatalf("healthy claude account scored exhausted: %+v", scores[0])
	}

	if len(transport.auths) == 0 {
		t.Fatal("no usage request reached the (fake) Anthropic endpoint")
	}
	for _, auth := range transport.auths {
		if auth == "Bearer boot-stale-token" {
			t.Fatal("sweep used the boot-stale in-memory token; it must re-read the stored credential")
		}
		if auth != "Bearer tok" {
			t.Fatalf("usage fetch used unexpected credential %q, want the stored token", auth)
		}
	}
}

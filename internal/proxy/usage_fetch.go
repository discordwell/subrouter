package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

var errOAuthUsageUnavailable = errors.New("OAuth usage unavailable")

// fetchAccountUsageLive dispatches subscription usage through the same
// provider source that owns the OAuth credential. Without this dispatch, a
// newer OAuth provider such as Kimi fell through to the legacy Codex endpoint,
// which could incorrectly zero a healthy account's routing score on reload.
//
// It also returns the saved reset a Claude usage read carries (PATCHES §46),
// decoded, and whether the windows are fresh as a whole. The reset rides on the
// same request as the windows; no provider makes a second one for it.
func (r *AccountRef) fetchAccountUsageLive(ctx context.Context, client *http.Client, account accounts.Account) ([]accounts.UsageWindow, *agentclaude.ResetStatus, bool, error) {
	if account.Provider == accounts.ProviderClaude && account.AuthMode == accounts.AuthModeOAuth {
		// The reading is as old as its read's start (PATCHES §29); every
		// live read of this daemon's own Claude account is recorded here,
		// and its Codex reads in fetchCodexUsageDetails (§92.1).
		started := time.Now()
		windows, reset, err := r.fetchClaudeOAuthUsageLive(ctx, client, account)
		// A 429 from the usage endpoint can carry Anthropic's own unified
		// figures (used and roll, per meter): each is a reading of its meter
		// (§99). An answer with none records nothing.
		var throttled *agentclaude.UsageThrottleError
		if err == nil || errors.As(err, &throttled) {
			r.history().observe(account, windows, started)
		}
		if err == nil {
			r.hearLogin(account, nil, started)
		}
		return windows, reset, true, err
	}
	if account.AuthMode == accounts.AuthModeOAuth {
		for _, source := range r.oauthSources {
			if source.Provider() != account.Provider {
				continue
			}
			usageSource, ok := source.(OAuthUsageSource)
			if !ok {
				return nil, nil, true, fmt.Errorf("%w for provider %q", errOAuthUsageUnavailable, account.Provider)
			}
			started := time.Now()
			plan, windows, err := usageSource.FetchUsage(ctx, client, account)
			r.hearLogin(account, err, started)
			if err == nil {
				r.keepUsageBeside(account, usageBeside{at: started, plan: plan})
			}
			return windows, nil, true, err
		}
	}
	if account.AuthMode == accounts.AuthModeOAuth && (account.Provider == "" || account.Provider == accounts.ProviderCodex) {
		details, _, err := r.fetchCodexUsageDetails(ctx, client, account)
		return details.Windows, nil, true, err
	}
	windows, err := fetchAccountUsageWindowsLive(ctx, client, account)
	return windows, nil, true, err
}

// fetchClaudeOAuthUsageLive reads one Claude OAuth account's windows and the
// saved reset its usage answer carries (PATCHES §46). It is upstream's
// fetchClaudeUsageWindowsReusingSupplementalWithFreshness (#535, #541, #625)
// with two fork rules:
//
//   - The saved reset is decoded from the same usage answer, so no second
//     request is made for it.
//   - Cached model-specific (supplemental) windows stand in for asking the
//     models only while they are younger than usageWindowsTTL, so every read
//     this returns is fresh. Upstream also reuses them up to
//     claudeSupplementalProbeTTL old and reports such a read as not fresh;
//     here a non-fresh score is dropped by a peer (remote_pool.go, PATCHES
//     §31, §52), which would take an idle box account out of the laptop's
//     ranking most of the time. Under traffic the passive reply headers keep
//     the supplemental cache younger than that, so the probe is still saved.
//
// A limit that each account has for a model alone (Fable's) and that no answer
// names counts as unused.
func (r *AccountRef) fetchClaudeOAuthUsageLive(ctx context.Context, client *http.Client, account accounts.Account) ([]accounts.UsageWindow, *agentclaude.ResetStatus, error) {
	var usage *agentclaude.UsageResponse
	var err error
	if r.claudeUsageScopeDeniedFor(ctx, account) {
		// This credential cannot read the usage endpoint. Asking again only
		// earns a 429 that would mark a healthy account throttled, so go
		// straight to the Messages probe, whose headers are its usage source.
		err = &agentclaude.UsageScopeError{Status: "403 Forbidden"}
	} else {
		usage, err = agentclaude.FetchUsage(ctx, client, account.Token)
		var scope *agentclaude.UsageScopeError
		if errors.As(err, &scope) {
			r.rememberClaudeUsageScopeDenied(account)
		}
	}
	windows := claudeUsageWindows(usage)
	var throttle *agentclaude.UsageThrottleError
	if errors.As(err, &throttle) {
		// The provider's usage endpoint supplied an explicit retry deadline.
		// Do not immediately issue the synthetic Messages probe as a fallback;
		// that would double traffic while the account is already throttled.
		// Keep any unified reset headers from that same response for status.
		return append([]accounts.UsageWindow(nil), throttle.Windows...), nil, err
	}
	var reset *agentclaude.ResetStatus
	if err == nil && usage != nil {
		// A malformed block is not read, never "none": reset stays nil.
		if status, statusErr := usage.ResetStatus(); statusErr == nil {
			reset = status
		}
	}
	if len(agentclaude.WithoutLimit(windows)) == 0 {
		// The ordinary endpoint's model bucket is newer than our probe cache.
		// Save it so a later ordinary response that omits the bucket does not
		// resurrect older supplemental evidence.
		r.rememberClaudeSupplemental(account, windows)
		return windows, reset, nil
	}
	if err == nil && r.readAfterClaimMissing(ctx, account, windows) {
		// The claim path's own read after a landed claim, whose answer left
		// out a meter the claim gave back (§102.1).
		return windows, reset, nil
	}

	// A successful primary fetch can use prior supplementary evidence without
	// another model request, while that evidence is young enough to rank on
	// (see the doc comment). On primary errors, leave the normal recovery
	// probe intact so its primary windows may recover a usable status.
	if err == nil && len(windows) > 0 {
		if supplemental, observedAt, ok := r.cachedClaudeSupplementalWithObservation(account, time.Now()); ok &&
			(len(supplemental) == 0 || time.Since(observedAt) < usageWindowsTTL) {
			windows = mergeUsageWindows(windows, supplemental)
			// Passive replies can supply only one model family's bucket. Keep
			// that evidence, but still ask for the missing bucket; otherwise a
			// fresh Opus-only observation makes Fable look unsupported and
			// suppresses the only question that can discover its quota.
			if len(supplemental) == 0 || len(agentclaude.WithoutLimit(windows)) == 0 {
				return agentclaude.WithUnusedLimits(windows), reset, nil
			}
		}
	}

	answered, probeErr := r.askClaudeLimits(ctx, client, account, agentclaude.WithoutLimit(windows))
	if probeErr == nil {
		if err == nil {
			r.rememberClaudeSupplemental(account, answered)
		}
		if err == nil {
			// The usage endpoint is authoritative for account-wide 5h/7d. A
			// probe rejection can carry exhausted 5h/7d headers for a healthy
			// account, so only its model-scoped buckets may be merged.
			windows = mergeUsageWindows(windows, supplementalClaudeWindows(answered))
		} else if hasAccountWindows(answered) {
			windows = mergeUsageWindows(windows, answered)
		}
	} else if err != nil {
		return nil, nil, probeErr
	}
	if err != nil && len(windows) == 0 {
		var scope *agentclaude.UsageScopeError
		if errors.As(err, &scope) {
			// The token works for inference; only its usage reading is
			// missing this time. That is not a bad credential.
			return nil, nil, errClaudeUsageProbeEmpty
		}
		return nil, nil, err
	}
	return agentclaude.WithUnusedLimits(windows), reset, nil
}

// fetchCodexPage reads the usage page of account at OpenAI. One that
// still shows the week which a claim ended is no reading (pageBeforeClaim).
func (r *AccountRef) fetchCodexPage(ctx context.Context, client *http.Client, account accounts.Account) (accounts.CodexUsageDetails, error) {
	started := time.Now()
	details, err := accounts.FetchCodexUsageDetails(ctx, client, account)
	if err == nil {
		err = r.sharedAutoResets().pageBeforeClaim(account, details.Windows, started)
	}
	return details, err
}

// usageBeside is what an account's last usage answer said beside its meters, which the
// window cache does not keep. at is when that answer was asked for.
type usageBeside struct {
	at      time.Time
	of      string // the provider's own id of the account: a login to another one shares nothing
	plan    string
	credits *accounts.CreditsInfo
	reset   *accounts.ComplimentaryResetInfo
}

func (r *AccountRef) keepUsageBeside(account accounts.Account, said usageBeside) {
	key := account.ID + "\x00" + string(accountProviderOrCodex(account))
	said.of = account.AccountID
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	if known := r.usageBesides[key]; known.of == said.of && known.at.After(said.at) {
		return
	}
	if r.usageBesides == nil {
		r.usageBesides = map[string]usageBeside{}
	}
	r.usageBesides[key] = said
}

// showUsageBeside puts what the account's last usage answer said beside its meters on row.
func (r *AccountRef) showUsageBeside(row *AccountUsageStatus, account accounts.Account) {
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	if said, ok := r.usageBesides[account.ID+"\x00"+string(accountProviderOrCodex(account))]; ok && said.of == account.AccountID {
		row.PlanType, row.Credits, row.ComplimentaryReset = said.plan, said.credits, said.reset
	}
}

// fetchCodexUsageDetails is the daemon's read of a Codex OAuth account's
// usage. When OpenAI refuses it with token_expired, which it does days before
// the JWT exp after a ChatGPT plan change, it renews that account's stored
// chain and reads once more with the new token. The bool reports whether this
// call renewed the chain.
func (r *AccountRef) fetchCodexUsageDetails(ctx context.Context, client *http.Client, account accounts.Account) (accounts.CodexUsageDetails, bool, error) {
	// Every live read of this daemon's own Codex account passes here, and
	// is recorded as old as its read's start (PATCHES §29, §92.1). Its count
	// is a reading of the account's credits (§102.1).
	record := func(account accounts.Account, started time.Time, details accounts.CodexUsageDetails, err error) {
		r.hearLogin(account, err, started)
		var refused *accounts.CodexUsageThrottleError
		if errors.As(err, &refused) && refused.RetryAt.After(time.Now()) {
			r.holdUsageReads(account, refused, refused.RetryAt)
		}
		if err == nil {
			r.history().observe(account, details.Windows, started)
			r.keepUsageBeside(account, usageBeside{at: started, plan: details.PlanType, credits: details.Credits, reset: details.ComplimentaryReset})
			r.noteResetBlockRead(accounts.ProviderCodex, account.ID, details.ComplimentaryReset, started, blockReadPathOf(ctx))
		}
	}
	started := time.Now()
	// OpenAI said when it answers again: whoever asks before that is only put off for
	// longer (PATCHES §171.8).
	if refused, held := r.usageHold(account); held {
		return accounts.CodexUsageDetails{}, false, refused
	}
	details, err := r.fetchCodexPage(ctx, client, account)
	if !accounts.CodexAccessTokenRejectedAsExpired(err) {
		record(account, started, details, err)
		return details, false, err
	}

	stored, ok, findErr := r.store.FindStoredKey(account.ID)
	if findErr != nil || !ok {
		return details, false, err
	}
	refreshCtx := accounts.WithCodexRefreshReason(ctx, "usage.token-expired")
	refreshed, didRefresh, refreshErr := r.store.RefreshStoredIfRejected(refreshCtx, r.client, stored, account.Token)
	r.noteCredResult(account, refreshErr)
	if refreshErr != nil {
		return accounts.CodexUsageDetails{}, false, refreshErr
	}
	next, ok := refreshed.Account(refreshed.SourcePath(r.store))
	if !ok {
		return details, false, err
	}
	r.replace(next)
	started = time.Now()
	details, err = r.fetchCodexPage(ctx, client, next)
	record(next, started, details, err)
	return details, didRefresh, err
}

// fetchAccountUsageWindows returns an account's usage windows, whether they
// are fresh (a recent successful fetch) versus a stale last-known-good
// fallback, and when they were read upstream (see
// fetchUsageWindowsCachedReason: a cache hit is as old as its entry).
func (s Server) fetchAccountUsageWindows(ctx context.Context, client *http.Client, account accounts.Account) ([]accounts.UsageWindow, bool, time.Time, error) {
	windows, fresh, measuredAt, _, err := s.AccountRef.fetchUsageWindowsCachedReason(ctx, client, account)
	return windows, fresh, measuredAt, err
}

func fetchAccountUsageWindowsLive(ctx context.Context, client *http.Client, account accounts.Account) ([]accounts.UsageWindow, error) {
	if account.Provider != "" && account.Provider != accounts.ProviderCodex {
		return nil, fmt.Errorf("%w for provider %q", errOAuthUsageUnavailable, account.Provider)
	}
	return accounts.FetchCodexUsage(ctx, client, account)
}

// hasAccountWindows: windows name a limit that every model spends.
func hasAccountWindows(windows []accounts.UsageWindow) bool {
	for _, window := range windows {
		if window.Name == "5h" || window.Name == "7d" {
			return true
		}
	}
	return false
}

func mergeUsageWindows(base, extra []accounts.UsageWindow) []accounts.UsageWindow {
	out := append([]accounts.UsageWindow(nil), base...)
	index := make(map[string]int, len(out))
	for i, window := range out {
		index[usageWindowMergeKey(window)] = i
	}
	for _, window := range extra {
		key := usageWindowMergeKey(window)
		if i, ok := index[key]; ok {
			out[i] = window
			continue
		}
		index[key] = len(out)
		out = append(out, window)
	}
	return out
}

func usageWindowMergeKey(window accounts.UsageWindow) string {
	return strings.ToLower(window.Name) + "\x00" + strings.ToLower(window.Feature)
}

const defaultUsageFetchTimeout = 10 * time.Second

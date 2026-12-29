package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// The ordinary OAuth usage endpoint is still checked at its existing cadence.
// Only the supplementary Messages probe is reused: its extra weekly windows
// change on a slower schedule, and a real quota rejection is handled on the
// inference path independently of this cache.
const claudeSupplementalProbeTTL = 10 * time.Minute

type claudeSupplementalUsage struct {
	windows []accounts.UsageWindow
	at      time.Time
	// Request start orders overlapping model observations independently of
	// when their headers arrive. The at field controls cache freshness.
	requestStarted time.Time
}

func claudeSupplementalCacheKey(account accounts.Account) string {
	// A re-login or access-token rotation bypasses the prior probe result.
	digest := sha256.Sum256([]byte(account.CredentialIdentity()))
	return string(account.Provider) + "\x00" + account.ID + "\x00" + hex.EncodeToString(digest[:])
}

// errClaudeUsageProbeEmpty is returned when a credential that cannot read the
// usage endpoint also got no limits from the Messages probe. The probe comes
// back empty on a transient overload, so this must not read as an
// authentication failure: its text is neither auth-like nor throttle-like,
// which keeps the last known usage and routing score in place.
var errClaudeUsageProbeEmpty = errors.New("Claude usage unavailable: the Messages probe returned no limits")

// claudeDoubt is a question of the daemon's own that Anthropic refused as if the whole account were spent, while the usage
// page failed and the last reading showed room. The reading stands. The page and the question go out as seldom as for a
// spent account all the same, until the page answers or the resets come that the refusal named (until, zero without any).
type claudeDoubt struct{ asked, until time.Time }

// errClaudeQuestionDoubted is not worded as a refused login or a throttle, so the last known usage and routing score stay.
var errClaudeQuestionDoubted = errors.New("Claude usage unavailable: the usage page fails, and Anthropic refuses the question for its limits")

// doubtsQuestion reports an answer to the question that says the account is spent against its last reading, and keeps that.
// One that no reading speaks against counts.
func (r *AccountRef) doubtsQuestion(account accounts.Account, answered []accounts.UsageWindow) bool {
	now, key := time.Now(), account.ID+"\x00"+string(account.Provider)
	until, _ := knownAccountWideQuotaReset(scoreFromUsageWindows(accounts.ProviderClaude, account.ID, answered), now)
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	delete(r.claudeDoubts, key)
	last := r.usageWindows[key]
	if !accountSpent(answered, now) || !hasAccountWindows(last.windows) || accountSpent(last.windows, now) ||
		last.credentialKey != "" && last.credentialKey != usageWindowsCredentialKey(account) {
		return false
	}
	if r.claudeDoubts == nil {
		r.claudeDoubts = map[string]claudeDoubt{}
	}
	r.claudeDoubts[key] = claudeDoubt{now, until}
	return true
}

// doubt is the one about account, zero without one. It outlives a renewed login, as the score of a spent account does.
func (r *AccountRef) doubt(account accounts.Account) claudeDoubt {
	if r == nil || account.Provider != accounts.ProviderClaude {
		return claudeDoubt{}
	}
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	return r.claudeDoubts[account.ID+"\x00"+string(account.Provider)]
}

// accountSpent: a limit that every model spends is used up in windows, and has not rolled since.
func accountSpent(windows []accounts.UsageWindow, now time.Time) bool {
	return slices.ContainsFunc(windows, func(window accounts.UsageWindow) bool {
		return (window.Name == "5h" || window.Name == "7d") && window.UsedPercent >= 100 && (window.ResetAt.IsZero() || now.Before(window.ResetAt))
	})
}

// claudeUsageScopeDeniedFor reports whether this exact credential cannot read
// the usage endpoint: either the endpoint already refused it for scope, or its
// recorded scopes rule the endpoint out. The recorded scopes are read once per
// credential, so a setup token never reaches the endpoint, on either the
// status sweep or the routing-score sweep, including right after a restart.
// The key includes the credential, so a re-login that carries the scope is
// asked afresh.
func (r *AccountRef) claudeUsageScopeDeniedFor(ctx context.Context, account accounts.Account) bool {
	key := claudeSupplementalCacheKey(account)
	r.usageWindowsMu.Lock()
	_, denied := r.claudeUsageScopeDenied[key]
	_, checked := r.claudeUsageScopeChecked[key]
	r.usageWindowsMu.Unlock()
	if denied || checked || account.Source == "" {
		return denied
	}
	credential, err := r.claudeStore.ReadCredential(ctx, account.Source)
	if err != nil || credential == nil || credential.AccessToken != account.Token {
		// Unreadable, or the store has moved on to another credential. Leave
		// it unknown; the endpoint's own answer still teaches the denial.
		return false
	}
	r.usageWindowsMu.Lock()
	if r.claudeUsageScopeChecked == nil {
		r.claudeUsageScopeChecked = map[string]struct{}{}
	}
	r.claudeUsageScopeChecked[key] = struct{}{}
	r.usageWindowsMu.Unlock()
	if !credential.LacksUsageScope() {
		return false
	}
	r.rememberClaudeUsageScopeDenied(account)
	return true
}

// rememberClaudeUsageScopeDenied records that this credential cannot use the
// ordinary usage endpoint and releases any persisted hold for that endpoint.
func (r *AccountRef) rememberClaudeUsageScopeDenied(account accounts.Account) {
	r.usageWindowsMu.Lock()
	if r.claudeUsageScopeDenied == nil {
		r.claudeUsageScopeDenied = map[string]struct{}{}
	}
	r.claudeUsageScopeDenied[claudeSupplementalCacheKey(account)] = struct{}{}
	// A throttle recorded for this credential came from that same endpoint.
	// It says nothing about the Messages probe, so it must not hold the
	// probe back for the rest of its retry window.
	cacheKey := account.ID + "\x00" + string(account.Provider)
	clearPersisted := false
	if failure, ok := r.usageWindowsFailures[usageWindowsFailureKey(cacheKey)]; ok &&
		(failure.credentialKey == "" || failure.credentialKey == usageWindowsCredentialKey(account)) {
		delete(r.usageWindowsFailures, usageWindowsFailureKey(cacheKey))
		clearPersisted = true
	}
	r.usageWindowsMu.Unlock()
	if clearPersisted {
		r.clearUsageThrottleState(cacheKey)
	}
}

func supplementalClaudeWindows(windows []accounts.UsageWindow) []accounts.UsageWindow {
	out := make([]accounts.UsageWindow, 0, len(windows))
	for _, window := range windows {
		// Only model-specific quota buckets belong in the supplemental cache.
		// Global 5h/7d and extra-usage balance must come from the current
		// ordinary status response; caching them would resurrect stale spend
		// or balance information on later incomplete responses.
		if window.Feature == "" {
			continue
		}
		out = append(out, window)
	}
	return out
}

// An authoritative exhausted model bucket needs no synthetic Messages probe
// before its reported reset. Healthy/unknown buckets keep a short freshness
// TTL because their utilization may continue changing.
func claudeSupplementalFreshEnough(cached claudeSupplementalUsage, now time.Time) bool {
	if now.Sub(cached.at) < claudeSupplementalProbeTTL {
		return true
	}
	if len(cached.windows) == 0 {
		return false
	}
	for _, window := range cached.windows {
		if window.UsedPercent < 100 || window.ResetAt.IsZero() || !now.Before(window.ResetAt) {
			return false
		}
	}
	return true
}

func (r *AccountRef) cachedClaudeSupplementalWithObservation(account accounts.Account, now time.Time) ([]accounts.UsageWindow, time.Time, bool) {
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	cached, ok := r.claudeSupplemental[claudeSupplementalCacheKey(account)]
	if !ok || !claudeSupplementalFreshEnough(cached, now) {
		return nil, time.Time{}, false
	}
	for _, window := range cached.windows {
		if window.UsedPercent >= 100 && window.ResetAt.IsZero() {
			// Exhaustion with an unknown reset has no defensible cache lifetime.
			// Request fresh evidence at the next ordinary quota refresh.
			return nil, time.Time{}, false
		}
		if !window.ResetAt.IsZero() && !now.Before(window.ResetAt) {
			// A quota reset invalidates previously observed utilization.
			return nil, time.Time{}, false
		}
	}
	// A successful empty probe also counts; it prevents needless periodic
	// retries when Anthropic returned no supplementary headers.
	copyOfWindows := append([]accounts.UsageWindow(nil), cached.windows...)
	for i := range copyOfWindows {
		if !copyOfWindows[i].ResetAt.IsZero() {
			remaining := int64(copyOfWindows[i].ResetAt.Sub(now).Seconds())
			if remaining < 0 {
				remaining = 0
			}
			copyOfWindows[i].ResetAfterSeconds = remaining
		}
	}
	return copyOfWindows, cached.at, true
}

func (r *AccountRef) rememberClaudeSupplemental(account accounts.Account, windows []accounts.UsageWindow) {
	supplemental := supplementalClaudeWindows(windows)
	for _, window := range supplemental {
		if window.UsedPercent >= 100 && window.ResetAt.IsZero() {
			// This authoritative result supersedes any older cached bucket.
			// Since its reset is unknown, keep no cache entry for this token.
			r.usageWindowsMu.Lock()
			delete(r.claudeSupplemental, claudeSupplementalCacheKey(account))
			r.usageWindowsMu.Unlock()
			return
		}
	}
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	if r.claudeSupplemental == nil {
		r.claudeSupplemental = map[string]claudeSupplementalUsage{}
	}
	now := time.Now()
	for key, value := range r.claudeSupplemental {
		if !claudeSupplementalFreshEnough(value, now) {
			delete(r.claudeSupplemental, key)
		}
	}
	r.claudeSupplemental[claudeSupplementalCacheKey(account)] = claudeSupplementalUsage{
		windows: append([]accounts.UsageWindow(nil), supplemental...),
		at:      now,
	}
}

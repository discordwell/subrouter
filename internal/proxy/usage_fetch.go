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

// The pages about an account that a daemon asks its provider for (readPage).
const (
	limitsPage  = "usage"   // at Anthropic its saved resets too
	creditsPage = "credits" // OpenAI's list of its saved resets
)

// pageRead is the last request for one of them.
type pageRead struct {
	began      time.Time
	over       chan struct{} // closed when it has ended
	credential string
	said       any
	err        error
}

func (p *pageRead) underWay() bool {
	select {
	case <-p.over:
		return false
	default:
		return true
	}
}

// ranOut reports a page that took longer than accounts.UsagePageTimeout.
func ranOut(err error) bool { return errors.Is(err, context.DeadlineExceeded) }

func pageKey(account accounts.Account, page string) string {
	return account.ID + "\x00" + string(accountProviderOrCodex(account)) + "\x00" + page
}

// readPage has a page about account from its provider by way of ask, and says when it was asked for. One that is slow
// because its provider is in trouble is not asked for by several at once: whoever wants it while a request is under way
// waits for that one and has its answer, if serves says that it is what he needs. One that was asked for before since is
// not, nor one that is outdated (outdatePages) or another login's, and he asks anew once it is over. A request lasts
// until its page has come or has run out of its time, whoever leaves meanwhile.
func readPage[T any](ctx context.Context, r *AccountRef, account accounts.Account, page string, since time.Time, serves func(T) bool, ask func(context.Context) (T, error)) (T, time.Time, error) {
	key, credential, mine := pageKey(account, page), usageWindowsCredentialKey(account), false
	for {
		r.usageWindowsMu.Lock()
		read := r.pages[key]
		if read == nil || !read.underWay() {
			read, mine = &pageRead{began: time.Now(), over: make(chan struct{}), credential: credential}, true
			if r.pages == nil {
				r.pages = map[string]*pageRead{}
			}
			r.pages[key] = read
			go func() {
				defer close(read.over)
				defer func() {
					if recovered := recover(); recovered != nil {
						read.err = fmt.Errorf("the reading of a page panicked: %v", recovered)
					}
				}()
				asking, cancel := context.WithTimeout(context.WithoutCancel(ctx), accounts.UsagePageTimeout)
				defer cancel()
				read.said, read.err = ask(asking)
			}()
		}
		r.usageWindowsMu.Unlock()
		select {
		case <-read.over:
		case <-ctx.Done():
			var none T
			return none, read.began, ctx.Err()
		}
		said, _ := read.said.(T)
		if mine || read.credential == credential && !read.began.Before(since) && !r.outdated(account, read.began) && (ranOut(read.err) || serves == nil || serves(said)) {
			return said, read.began, read.err
		}
	}
}

// outdatePages has nobody go by a page about account that was asked for before now: a request for a reset goes out, or
// its answer has come. It is written down, since the next worker would find that reset unused.
func (r *AccountRef) outdatePages(account accounts.Account) {
	r.usageWindowsMu.Lock()
	if r.pagesOutdated == nil {
		r.pagesOutdated = map[string]time.Time{}
	}
	r.pagesOutdated[pageKey(account, "")] = time.Now()
	r.usageWindowsMu.Unlock()
	r.persistUsageStatusSnapshot(nil)
}

func (r *AccountRef) outdated(account accounts.Account, asked time.Time) bool {
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	return asked.Before(r.pagesOutdated[pageKey(account, "")])
}

// usagePageRests is the error of account's usage page when it ran out of its time or left the question in doubt, for as long
// as a reading would have lasted: the next request goes to a provider in trouble when it would have gone anyway.
func (r *AccountRef) usagePageRests(account accounts.Account) error {
	if time.Since(r.doubt(account).asked) < usageWindowsTTL {
		return errClaudeQuestionDoubted
	}
	r.usageWindowsMu.Lock()
	last := r.pages[pageKey(account, limitsPage)]
	r.usageWindowsMu.Unlock()
	if last == nil || last.underWay() || !ranOut(last.err) || time.Since(last.began) >= usageWindowsTTL ||
		last.credential != usageWindowsCredentialKey(account) || r.outdated(account, last.began) {
		return nil
	}
	return last.err
}

// claudePage is Anthropic's page about an account's usage and its saved resets.
type claudePage struct {
	usage  *agentclaude.UsageResponse
	resets *agentclaude.ResetStatus // nil without an answer about them
	// own is Claude Code's own look at the resets, which leaves out what was paid for.
	own bool
}

// readClaudeUsage is the page as the daemon looks at an account's usage.
func (r *AccountRef) readClaudeUsage(ctx context.Context, client *http.Client, account accounts.Account) (claudePage, time.Time, error) {
	return readPage(ctx, r, account, limitsPage, time.Time{}, func(p claudePage) bool { return !p.own }, func(ctx context.Context) (claudePage, error) {
		usage, err := agentclaude.FetchUsage(ctx, client, account.Token)
		page := claudePage{usage: usage}
		if err == nil && usage != nil {
			// A malformed block is not read, never "none".
			page.resets, _ = usage.ResetStatus()
		}
		return page, err
	})
}

// readClaudeResets is Claude Code's own look at the saved resets, or the page as it is being read already when that names
// them too and was asked for since then.
func (r *AccountRef) readClaudeResets(ctx context.Context, account accounts.Account, since time.Time) (claudePage, time.Time, error) {
	return readPage(ctx, r, account, limitsPage, since, func(p claudePage) bool { return p.own || p.resets != nil }, func(ctx context.Context) (claudePage, error) {
		usage, resets, err := agentclaude.FetchResetStatus(ctx, r.client, account.Token)
		return claudePage{usage: usage, resets: resets, own: true}, err
	})
}

// readCodexCredits is OpenAI's list of an account's saved resets.
func (r *AccountRef) readCodexCredits(ctx context.Context, account accounts.Account) ([]accounts.RateLimitResetCredit, time.Time, error) {
	return readPage(ctx, r, account, creditsPage, time.Time{}, nil, func(ctx context.Context) ([]accounts.RateLimitResetCredit, error) {
		return accounts.ListRateLimitResetCredits(ctx, r.client, account)
	})
}

// fetchAccountUsageLive dispatches subscription usage through the same
// provider source that owns the OAuth credential. Without this dispatch, a
// newer OAuth provider such as Kimi fell through to the legacy Codex endpoint,
// which could incorrectly zero a healthy account's routing score on reload.
//
// It also returns the saved reset a Claude usage read carries (PATCHES §46),
// decoded, whether the windows are fresh as a whole, and when the page was asked
// for. The reset rides on the same request as the windows; no provider makes a
// second one for it.
func (r *AccountRef) fetchAccountUsageLive(ctx context.Context, client *http.Client, account accounts.Account) ([]accounts.UsageWindow, *agentclaude.ResetStatus, bool, time.Time, error) {
	if account.Provider == accounts.ProviderClaude && account.AuthMode == accounts.AuthModeOAuth {
		// The reading is as old as its read's start (PATCHES §29); every
		// live read of this daemon's own Claude account is recorded here,
		// and its Codex reads in fetchCodexUsageDetails (§92.1).
		started, page, err := time.Now(), claudePage{}, error(nil)
		if r.claudeUsageScopeDeniedFor(ctx, account) {
			// This credential cannot read the usage endpoint. Asking again only
			// earns a 429 that would mark a healthy account throttled, so go
			// straight to the Messages probe, whose headers are its usage source.
			err = &agentclaude.UsageScopeError{Status: "403 Forbidden"}
		} else if page, started, err = r.readClaudeUsage(ctx, client, account); ranOut(err) {
			return nil, nil, true, started, err
		}
		windows, reset, err := r.fetchClaudeOAuthUsageLive(ctx, client, account, page, err)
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
		return windows, reset, true, started, err
	}
	if account.AuthMode == accounts.AuthModeOAuth {
		for _, source := range r.oauthSources {
			if source.Provider() != account.Provider {
				continue
			}
			usageSource, ok := source.(OAuthUsageSource)
			if !ok {
				return nil, nil, true, time.Now(), fmt.Errorf("%w for provider %q", errOAuthUsageUnavailable, account.Provider)
			}
			page, started, err := readPage(ctx, r, account, limitsPage, time.Time{}, nil, func(ctx context.Context) (page accounts.CodexUsageDetails, err error) {
				page.PlanType, page.Windows, err = usageSource.FetchUsage(ctx, r.asks(source.Provider(), client), account)
				return page, err
			})
			r.hearLogin(account, err, started)
			if err == nil {
				r.keepUsageBeside(account, usageBeside{at: started, plan: page.PlanType})
			}
			return page.Windows, nil, true, started, err
		}
	}
	if account.AuthMode == accounts.AuthModeOAuth && (account.Provider == "" || account.Provider == accounts.ProviderCodex) {
		details, _, started, err := r.fetchCodexUsageDetails(ctx, client, account)
		return details.Windows, nil, true, started, err
	}
	started := time.Now()
	windows, err := fetchAccountUsageWindowsLive(ctx, client, account)
	return windows, nil, true, started, err
}

// fetchClaudeOAuthUsageLive makes one Claude OAuth account's windows and its saved
// reset (PATCHES §46) from its usage page, or from what err says of it. It is upstream's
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
func (r *AccountRef) fetchClaudeOAuthUsageLive(ctx context.Context, client *http.Client, account accounts.Account, page claudePage, err error) ([]accounts.UsageWindow, *agentclaude.ResetStatus, error) {
	var denied *agentclaude.UsageScopeError
	if errors.As(err, &denied) {
		r.rememberClaudeUsageScopeDenied(account)
	}
	windows, reset := claudeUsageWindows(page.usage), page.resets
	var throttle *agentclaude.UsageThrottleError
	if errors.As(err, &throttle) {
		// The provider's usage endpoint supplied an explicit retry deadline.
		// Do not immediately issue the synthetic Messages probe as a fallback;
		// that would double traffic while the account is already throttled.
		// Keep any unified reset headers from that same response for status.
		return append([]accounts.UsageWindow(nil), throttle.Windows...), nil, err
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
			// Nor may such a rejection replace a reading that shows room, while the page
			// fails: the account got no chat until the reset that the rejection named.
			if denied == nil && r.doubtsQuestion(account, answered) {
				return nil, nil, errClaudeQuestionDoubted
			}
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

// fetchCodexPage reads the usage page of account at OpenAI, as it was since then or is now. One that
// still shows the week which a claim ended is no reading (pageBeforeClaim). When OpenAI refuses it and says
// when it answers again, no usage read of the account goes before that, whoever asked for this one.
func (r *AccountRef) fetchCodexPage(ctx context.Context, client *http.Client, account accounts.Account, since time.Time) (accounts.CodexUsageDetails, time.Time, error) {
	details, started, err := readPage(ctx, r, account, limitsPage, since, nil, func(ctx context.Context) (accounts.CodexUsageDetails, error) {
		return accounts.FetchCodexUsageDetails(ctx, client, account)
	})
	var refused *accounts.CodexUsageThrottleError
	if err == nil {
		err = r.sharedAutoResets().pageBeforeClaim(account, details.Windows, started)
	} else if errors.As(err, &refused) && refused.RetryAt.After(time.Now()) {
		r.holdUsageReads(account, refused, refused.RetryAt)
	}
	return details, started, err
}

// usageBeside is what an account's last usage answer said beside its meters, which the
// window cache does not keep. at is when that answer was asked for.
type usageBeside struct {
	at      time.Time
	plan    string
	credits *accounts.CreditsInfo
	reset   *accounts.ComplimentaryResetInfo
}

func (r *AccountRef) keepUsageBeside(account accounts.Account, said usageBeside) {
	key := account.ID + "\x00" + string(accountProviderOrCodex(account))
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	if r.usageBesides[key].at.After(said.at) {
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
	if said, ok := r.usageBesides[account.ID+"\x00"+string(accountProviderOrCodex(account))]; ok {
		row.PlanType, row.Credits, row.ComplimentaryReset = said.plan, said.credits, said.reset
	}
}

// creditsLeft is whether the account has credits by its last usage answer (accounts.CreditsInfo.Left).
func (r *AccountRef) creditsLeft(account accounts.Account) bool {
	if r == nil {
		return false
	}
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	return r.usageBesides[account.ID+"\x00"+string(accountProviderOrCodex(account))].credits.Left()
}

// fetchCodexUsageDetails is the daemon's read of a Codex OAuth account's
// usage. When OpenAI refuses it with token_expired, which it does days before
// the JWT exp after a ChatGPT plan change, it renews that account's stored
// chain and reads once more with the new token. The bool reports whether this
// call renewed the chain, and the time is when the page was asked for.
func (r *AccountRef) fetchCodexUsageDetails(ctx context.Context, client *http.Client, account accounts.Account) (accounts.CodexUsageDetails, bool, time.Time, error) {
	// Every live read of this daemon's own Codex account passes here, and
	// is recorded as old as its read's start (PATCHES §29, §92.1). Its count
	// is a reading of the account's credits (§102.1).
	record := func(account accounts.Account, started time.Time, details accounts.CodexUsageDetails, err error) {
		r.hearLogin(account, err, started)
		if err == nil {
			r.history().observe(account, details.Windows, started)
			r.keepUsageBeside(account, usageBeside{at: started, plan: details.PlanType, credits: details.Credits, reset: details.ComplimentaryReset})
			r.noteResetBlockRead(accounts.ProviderCodex, account.ID, details.ComplimentaryReset, started, blockReadPathOf(ctx))
		}
	}
	// OpenAI said when it answers again: whoever asks before that is only put off for
	// longer (PATCHES §171.8).
	if refused, held := r.usageHold(account); held {
		return accounts.CodexUsageDetails{}, false, time.Now(), refused
	}
	details, started, err := r.fetchCodexPage(ctx, client, account, time.Time{})
	if !accounts.CodexAccessTokenRejectedAsExpired(err) {
		record(account, started, details, err)
		return details, false, started, err
	}

	stored, ok, findErr := r.store.FindStoredKey(account.ID)
	if findErr != nil || !ok {
		return details, false, started, err
	}
	refreshCtx := accounts.WithCodexRefreshReason(ctx, "usage.token-expired")
	refreshed, didRefresh, refreshErr := r.store.RefreshStoredIfRejected(refreshCtx, r.client, stored, account.Token)
	r.noteCredResult(account, refreshErr)
	if refreshErr != nil {
		return accounts.CodexUsageDetails{}, false, started, refreshErr
	}
	next, ok := refreshed.Account(refreshed.SourcePath(r.store))
	if !ok {
		return details, false, started, err
	}
	r.replace(next)
	details, started, err = r.fetchCodexPage(ctx, client, next, time.Time{})
	record(next, started, details, err)
	return details, didRefresh, started, err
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

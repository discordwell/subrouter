package proxy

// Claiming a Claude account's saved usage-limit reset (PATCHES §46, §46.7).
//
// The daemon claims, never the CLI, because the daemon is the account's only
// refresher: a claim needs a live access token, and a second process
// refreshing a Claude login rotates the refresh token out from under the
// daemon and kills the account. So the claim takes its token from the same
// store path the usage sweep uses, and never refreshes on its own -- a 401
// is reported, not retried.
//
// A request that does not say dry_run:false is a preview, and a claim must
// repeat the account (confirm_account); since §46.7 `sr claude reset <name>`
// fills that in and claims in one call, with no preview first (the owner's
// decision, 2026-09-29). The claim picks Anthropic's next_grant_id from the
// sweep's cached block when that is fresh, and reads live only otherwise:
// Anthropic's usage endpoint rate-limits per login, and the old preview's
// read plus the claim's own re-read was enough to draw a 429. Any 429 -- a
// status read, the profile read, the claim POST -- is waited out (its
// Retry-After, else 30 s, 60 s, 90 s) inside one bounded budget, and a claim
// POST that drew a 429 is resent with the SAME request_id. Claims on one
// account are serialized, and the request_id is logged before every POST. After a
// claim whose answer got lost the next one asks first what became of it, and never
// moves on to another reset by itself (§170.4, §170.5, last_claim.go).

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
)

// ClaudeResetPath is the claim route. Admin-gated; on the public listener only
// with public_admin and a named admin-role token (PATCHES §46.9).
const ClaudeResetPath = "/_subrouter/claude-reset"

const (
	// ClaudeResetBudget bounds a whole call on the daemon: a refresh, the
	// reads, up to claudeResetRateLimitBound spent waiting out 429s, the
	// claim (25 s a try) and the re-read after it. The CLI waits longer than
	// this, so it always gets the daemon's answer.
	ClaudeResetBudget = 6 * time.Minute
	// claudeResetRateLimitBound is the most one call spends waiting out
	// Anthropic's 429s, over every read and claim try together.
	claudeResetRateLimitBound = 4 * time.Minute
	// claudeResetClaimReserve is kept back from the budget for the claim POST
	// and the re-read after it, which may take 25 and 30 seconds: a wait that
	// would eat into it is not taken.
	claudeResetClaimReserve = time.Minute
	// claudeResetCacheFresh is how old a cached saved-reset block (the
	// sweep's usage read, or Claude Code's own read) may be for a claim to
	// take its next_grant_id without reading live. Only a claimable answer is
	// taken from the cache; a refusal is read again live before it is given.
	claudeResetCacheFresh = 30 * time.Minute
	// claudeResetCacheFallback is how old a cached block may be to stand in
	// for a live read that stayed unreadable (a 429 past the bound, a 5xx).
	claudeResetCacheFallback = 24 * time.Hour
)

// claudeResetBackoff is the wait after the n-th 429 when Anthropic sends no
// Retry-After; past the end it repeats the last.
var claudeResetBackoff = []time.Duration{30 * time.Second, 60 * time.Second, 90 * time.Second}

// claudeResetSleep waits d, or until ctx ends. A var only so tests do not
// sit through real backoff; production never changes it.
var claudeResetSleep = func(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// ClaudeResetRequest is the route's body. DryRun is a pointer so that a body
// that does not say dry_run:false is a preview: nothing is ever spent by
// omission.
type ClaudeResetRequest struct {
	Account   string `json:"account"`
	DryRun    *bool  `json:"dry_run,omitempty"`
	GrantID   string `json:"grant_id,omitempty"`
	RequestID string `json:"request_id,omitempty"`
	// ConfirmAccount must repeat Account for a claim (dry_run:false): a
	// bare dry_run:false is refused with 400, so no process spends a reset
	// with one careless request. `sr claude reset` fills it in.
	ConfirmAccount string `json:"confirm_account,omitempty"`
	// ExpectedOrganization, when given, is the organization the caller
	// expects the claim to go to; the daemon refuses when the account's live
	// profile names another. Optional since §46.7 (the one-call CLI sends
	// none).
	ExpectedOrganization string `json:"expected_organization,omitempty"`
	// Early is accepted and ignored since §46.7: a claim no longer needs it
	// when none of the limits the grant clears is exhausted (the answer
	// says so after the fact, EarlyUse).
	Early bool `json:"early,omitempty"`
	// Seen is what somebody who asks by hand saw. A claim that finds another week
	// or fewer resets uses nothing (§170.6).
	Seen *SeenReset `json:"seen,omitempty"`
	// check, set only by an automatic claim (§93.2), judges the meters of the
	// read the call goes by, after its reads and waits and before anything is
	// sent: an error is the refusal. readLive, set with it at a reading moment
	// (§94.2) and before an expiry, makes that read a live one, never the cache.
	// lastMinutes, set with both just before an expiry (§169), tries the live read
	// once, since a wait would eat the time that is left, and when it fails goes
	// by the last answered one as a claim by hand does. lastHour tries a reset too
	// that is given only at a limit (claudeGrantWaitsOnlyForALimit).
	check       func(windows []accounts.UsageWindow, at time.Time) error
	readLive    bool
	lastMinutes bool
	lastHour    bool
	// auto is the automatic claim that asks, nil for one by hand, and since is when
	// it found the account at its limit (autoResetFacts.spentSince).
	auto  *autoResetClaim
	since time.Time
}

// ClaudeResetResponse is what one call found and, for a claim, what came
// back. Result and Reason are Anthropic's, verbatim.
type ClaudeResetResponse struct {
	Account string `json:"account"`
	DryRun  bool   `json:"dry_run"`
	// Status is the cedar_ember block this call went by: a live read, or the
	// daemon's cached one (StatusSource).
	Status *agentclaude.ResetStatus `json:"status,omitempty"`
	// StatusSource is "live" (read by this call) or "cache" (the daemon's
	// last read, StatusAgeSeconds old).
	StatusSource     string `json:"status_source,omitempty"`
	StatusAgeSeconds int64  `json:"status_age_seconds,omitempty"`
	// Windows are the meters from the same read (before any claim).
	Windows []accounts.UsageWindow `json:"windows,omitempty"`
	// Grant is the grant claimed, or that would be claimed, or (when the
	// call refuses) the one the refusal is about.
	Grant *agentclaude.ResetGrant `json:"grant,omitempty"`
	// Organization and AccountEmail are the live profile this call read:
	// who a claim is addressed to.
	Organization string `json:"organization,omitempty"`
	AccountEmail string `json:"account_email,omitempty"`
	// EarlyUse is set when none of the limits the grant clears was exhausted
	// in the status this call went by: a claim then spends the reset before
	// it is needed. Reported, never a refusal (§46.7).
	EarlyUse  bool `json:"early_use,omitempty"`
	Claimable bool `json:"claimable"`
	// Refusal is why the daemon will not send a claim. Nothing was sent.
	Refusal string `json:"refusal,omitempty"`
	// Claimed is true when a claim request was sent upstream.
	Claimed          bool                   `json:"claimed,omitempty"`
	RequestID        string                 `json:"request_id,omitempty"`
	Result           string                 `json:"result,omitempty"`
	AnsweredResult   string                 `json:"answered_result,omitempty"`
	Reason           string                 `json:"reason,omitempty"`
	ResetsLeftBefore *int                   `json:"resets_left_before,omitempty"`
	ResetsLeftAfter  *int                   `json:"resets_left_after,omitempty"`
	Cleared          []string               `json:"cleared,omitempty"`
	WeeklyResetsAt   string                 `json:"weekly_resets_at,omitempty"`
	CooldownUntil    string                 `json:"cooldown_until,omitempty"`
	HTTPStatus       int                    `json:"http_status,omitempty"`
	WindowsAfter     []accounts.UsageWindow `json:"windows_after,omitempty"`
	// ClaimAttempts counts the claim POSTs this call sent, all with
	// RequestID: more than one only after a 429.
	ClaimAttempts int `json:"claim_attempts,omitempty"`
	// RateLimitWaitSeconds is how long this call waited out Anthropic's 429s.
	RateLimitWaitSeconds int64 `json:"rate_limit_wait_seconds,omitempty"`
	// Unconfirmed is set when this claim, or an earlier one on the same
	// grant, may have landed without a definite answer: the daemon keeps
	// RequestID, and the next claim on the account asks what became of it.
	Unconfirmed bool   `json:"unconfirmed,omitempty"`
	Error       string `json:"error,omitempty"`
	// FoundUsed is a reset that no answer, but a reading after the claim says was
	// used. Result is then reset, and AnsweredResult what the answer said.
	FoundUsed bool `json:"found_used,omitempty"`
	// Lost is the claim that Unconfirmed or FoundUsed is about.
	Lost *LostClaim `json:"lost,omitempty"`
	// readAfter is how the read behind WindowsAfter went, for an automatic
	// claim (§99); never on the route's answer.
	readAfter resetReadAfter
}

func (s Server) handleClaudeReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.AccountRef == nil {
		http.Error(w, "account store not configured", http.StatusInternalServerError)
		return
	}
	var request ClaudeResetRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&request); err != nil {
		http.Error(w, "invalid claude-reset request", http.StatusBadRequest)
		return
	}
	request.Account = strings.TrimSpace(request.Account)
	request.GrantID = strings.TrimSpace(request.GrantID)
	request.RequestID = strings.TrimSpace(request.RequestID)
	request.ExpectedOrganization = strings.TrimSpace(request.ExpectedOrganization)
	if request.Account == "" {
		http.Error(w, "account is required", http.StatusBadRequest)
		return
	}
	if request.GrantID != "" && !agentclaude.ResetGrantIDPattern.MatchString(request.GrantID) {
		http.Error(w, "grant_id is malformed", http.StatusBadRequest)
		return
	}
	if request.RequestID != "" && !agentclaude.ResetRequestIDPattern.MatchString(request.RequestID) {
		http.Error(w, "request_id is malformed", http.StatusBadRequest)
		return
	}
	if request.DryRun != nil && !*request.DryRun && strings.TrimSpace(request.ConfirmAccount) != request.Account {
		// A claim spends a one-time reset: it must name the account twice,
		// or nothing is read at all.
		http.Error(w, "a claim (dry_run:false) must repeat the account in confirm_account; nothing was claimed", http.StatusBadRequest)
		return
	}
	// One deadline, two contexts. caller ends when the caller hangs up: it
	// bounds the waits (for the account's claim lock and out 429s), and no
	// claim is sent once it has ended. work outlives the caller: once a POST
	// is on the wire its answer must be read and logged, whatever the CLI
	// does. The CLI's own timeout is longer than ClaudeResetBudget.
	deadline := time.Now().Add(ClaudeResetBudget)
	caller, cancelCaller := context.WithDeadline(r.Context(), deadline)
	defer cancelCaller()
	work, cancelWork := context.WithDeadline(context.WithoutCancel(r.Context()), deadline)
	defer cancelWork()
	response, status := s.claudeReset(work, caller, request)
	w.Header().Set("Cache-Control", "no-store")
	if status != http.StatusOK {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(response)
		return
	}
	writeJSON(w, response)
}

// resetPacer spends one claim's patience with the provider's 429s: every wait,
// for every read and claim try, comes out of one bound.
type resetPacer struct {
	// patient is false for a preview: a preview never waits.
	patient bool
	bound   time.Duration
	waited  time.Duration
	tries   int
}

// wait sleeps before the next try after a 429: retryAfter when the provider sent
// one, else the next step of claudeResetBackoff. It reports false, without
// waiting, when the wait would pass the bound or leave too little of ctx's
// deadline for the claim, and false when ctx ends during it.
func (p *resetPacer) wait(ctx context.Context, retryAfter time.Duration) bool {
	if p == nil || !p.patient {
		return false
	}
	d := retryAfter
	if d <= 0 {
		d = claudeResetBackoff[min(p.tries, len(claudeResetBackoff)-1)]
	}
	if d < time.Second {
		d = time.Second
	}
	if p.waited+d > p.bound {
		return false
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < d+claudeResetClaimReserve {
		return false
	}
	p.tries++
	if err := claudeResetSleep(ctx, d); err != nil {
		return false
	}
	p.waited += d
	return true
}

func (p *resetPacer) waitedSeconds() int64 {
	if p == nil {
		return 0
	}
	return int64(p.waited / time.Second)
}

// lockResetClaim takes the claim lock of the account with autoResetKey key -- one
// claim per account at a time, start to finish, or two concurrent claims would
// each read the reset as unused and send two requests -- waiting no longer than ctx.
func (r *AccountRef) lockResetClaim(ctx context.Context, key string) (func(), error) {
	r.claudeResetMu.Lock()
	if r.resetClaimLocks == nil {
		r.resetClaimLocks = map[string]chan struct{}{}
	}
	lock, ok := r.resetClaimLocks[key]
	if !ok {
		lock = make(chan struct{}, 1)
		r.resetClaimLocks[key] = lock
	}
	r.claudeResetMu.Unlock()
	unlock := func() { <-lock }
	// A free lock is taken at once, whatever ctx says; only a wait for a
	// held one ends with ctx.
	select {
	case lock <- struct{}{}:
		return unlock, nil
	default:
	}
	select {
	case lock <- struct{}{}:
		return unlock, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// claudeResetState is the saved-reset block a call goes by, and where it
// came from.
type claudeResetState struct {
	status  *agentclaude.ResetStatus
	windows []accounts.UsageWindow
	source  string
	at      time.Time
}

// readClaudeResetStatus reads account's block live with Claude Code's own
// query, waiting out 429s through pacer. A 401/403 comes back at once as
// *agentclaude.ResetHTTPError, never refreshed or retried.
func (s Server) readClaudeResetStatus(work, caller context.Context, account accounts.Account, since time.Time, pacer *resetPacer) (claudeResetState, error) {
	ref := s.AccountRef
	for {
		// A block is as old as the read that asked for it: stamped when it
		// was sent, so a read begun before a claim never passes for one
		// after it.
		page, started, err := ref.readClaudeResets(work, account, since)
		usage, status := page.usage, page.resets
		if err == nil {
			windows := displayClaudeWindows(claudeUsageWindows(usage))
			ref.noteClaudeResetStatus(account.ID, account.Token, status, windows, started)
			ref.noteResetBlockRead(accounts.ProviderClaude, account.ID, agentclaude.ResetInfo(status, started), started, readByClaimRoute)
			ref.history().observe(account, windows, started)
			return claudeResetState{status: status, windows: windows, source: "live", at: started}, nil
		}
		var httpErr *agentclaude.ResetHTTPError
		if errors.As(err, &httpErr) && httpErr.RateLimited() {
			if s.Logger != nil {
				s.Logger.Warn("claude reset status read rate limited", "account", account.ID,
					"retry_after", httpErr.RetryAfter.String(), "waited", pacer.waited.String())
			}
			if pacer.wait(caller, httpErr.RetryAfter) {
				continue
			}
		}
		state := claudeResetState{}
		if usage != nil {
			state.windows = displayClaudeWindows(claudeUsageWindows(usage))
		}
		return state, err
	}
}

// readClaudeResetProfile reads account's profile, waiting out 429s through
// pacer. Read on every call, never cached: the claim goes to the
// organization of the login the account holds NOW.
func (s Server) readClaudeResetProfile(work, caller context.Context, account accounts.Account, pacer *resetPacer) (agentclaude.ResetProfile, error) {
	for {
		profile, err := agentclaude.FetchResetProfile(work, s.AccountRef.client, account.Token)
		var httpErr *agentclaude.ResetHTTPError
		if err != nil && errors.As(err, &httpErr) && httpErr.RateLimited() && pacer.wait(caller, httpErr.RetryAfter) {
			continue
		}
		return profile, err
	}
}

// claudeReset is one call of the route. work carries the budget and outlives
// the caller; caller ends when the caller hangs up (see handleClaudeReset).
func (s Server) claudeReset(work, caller context.Context, request ClaudeResetRequest) (response ClaudeResetResponse, code int) {
	ref := s.AccountRef
	dryRun := request.DryRun == nil || *request.DryRun
	response = ClaudeResetResponse{Account: request.Account, DryRun: dryRun}
	profile, found, err := ref.findClaudeResetProfile(request.Account)
	if err != nil {
		response.Error = err.Error()
		return response, http.StatusConflict
	}
	if !found {
		response.Error = fmt.Sprintf("this daemon holds no Claude account named %q", request.Account)
		return response, http.StatusNotFound
	}
	response.Account = profile.Name
	key := autoResetKey(accounts.Account{ID: profile.Name, Provider: accounts.ProviderClaude})
	if !dryRun {
		// The wait for another claim on this account ends in time to leave
		// this one its claim and re-read (claudeResetClaimReserve).
		lockCtx := caller
		if deadline, ok := caller.Deadline(); ok {
			var cancelLock context.CancelFunc
			lockCtx, cancelLock = context.WithDeadline(caller, deadline.Add(-claudeResetClaimReserve))
			defer cancelLock()
		}
		unlock, err := ref.lockResetClaim(lockCtx, key)
		if err != nil {
			response.Error = "another claim on this account was still running when this call gave up waiting for it; nothing was sent"
			return response, http.StatusConflict
		}
		defer unlock()
	}
	// The sweep's own path to a live token: refreshed only if it has expired,
	// under the store's single-refresher lock. Nothing below refreshes again.
	account, credential, _, err := ref.claudeStore.RefreshCredentialDetailsIfExpired(work, ref.client, profile)
	if err != nil {
		response.Error = "could not get a live token for this account: " + err.Error()
		return response, http.StatusOK
	}
	ref.replace(account)
	if agentclaude.CredentialCannotReadResets(credential) {
		response.Refusal = "this account holds a setup token (scope user:inference), which can neither read nor claim " +
			"a saved reset; only a browser login (sr claude addr) can"
		return response, http.StatusOK
	}
	pacer := &resetPacer{patient: !dryRun, bound: claudeResetRateLimitBound}
	defer func() { response.RateLimitWaitSeconds = pacer.waitedSeconds() }()
	var earlier autoResetLatch
	asks := false
	if !dryRun {
		if earlier, asks = s.claimBefore(key, request.auto); asks {
			response.Lost, response.RequestID, response.Unconfirmed = earlier.lost(true), earlier.Request, true
		}
	}

	// The block to go by: the daemon's own recent read when it offers a
	// claimable grant, else a live read. A refusal is never taken from the
	// cache: it may predate the limit the account is at now. The cache holds
	// only blocks this login read after the account's last claim POST.
	now := time.Now()
	cached := ref.cachedClaudeResetState(account.ID, account.Token)
	if answered, at, ok := ref.cachedClaudeSupplementalWithObservation(account, now); ok && cached.status != nil && !at.Before(cached.at) {
		// The answers' Fable figure, which the row shows too.
		cached.windows = mergeUsageWindows(cached.windows, answered)
	}
	var state claudeResetState
	var grant *agentclaude.ResetGrant
	refusal := ""
	changed := func(state claudeResetState) string {
		if info := agentclaude.ResetInfo(state.status, now); info != nil && !dryRun && !asks {
			return request.Seen.changed(accounts.ProviderClaude, state.windows, info.Remaining)
		}
		return ""
	}
	if cached.status != nil && now.Sub(cached.at) < claudeResetCacheFresh && !request.readLive && !asks {
		// What he saw may be newer than the cache, but not when a claim landed since.
		if changed(cached) != "" {
			if earlier.Landed && now.Sub(earlier.sentAt()) < claudeResetCacheFresh {
				state = cached
			}
		} else if g, why := chooseClaudeResetGrant(cached.status, request.GrantID, now); why == "" {
			state, grant = cached, g
		}
	}
	metersAt := state.at // when state's windows were read
	if state.status == nil {
		reads := pacer
		if request.lastMinutes && cached.status != nil {
			reads = &resetPacer{}
		}
		over := s.claimWaits(dryRun, account, request.GrantID)
		defer func() { over(cmp.Or(response.Refusal, response.Error)) }()
		live, err := s.readClaudeResetStatus(work, caller, account, request.since, reads)
		// A page that says nothing of the resets is no answer about them (§170.7).
		silent := err == nil && (live.status == nil || agentclaude.ResetStatusUnread(live.status)) && (!request.readLive || request.lastMinutes)
		var httpErr *agentclaude.ResetHTTPError
		switch {
		case err != nil && errors.As(err, &httpErr) && httpErr.Unauthorized():
			response.Result = agentclaude.ResetResultAuthError
			response.HTTPStatus = httpErr.StatusCode
			response.Error = fmt.Sprintf("Anthropic answered %s to the reset status read; the daemon did not refresh or retry", httpErr.Status)
			return response, http.StatusOK
		case err != nil && request.readLive && !request.lastMinutes:
			response.Refusal = "the live reading before the claim failed: " + err.Error()
			return response, http.StatusOK
		case (err != nil || silent) && cached.status != nil && time.Since(cached.at) < claudeResetCacheFallback &&
			!(asks && earlier.fate(earlier.claudeListing(ref.sharedAutoResets(), cached)) == claimFateUnknown):
			// The live read stayed unreadable (a 429 past the bound, a 5xx):
			// the daemon's last read is the best there is, and the claim's
			// answer is Anthropic's word either way.
			if s.Logger != nil {
				s.Logger.Warn("claude reset status read failed; using the cached block", "account", profile.Name,
					"error", err, "silent", silent, "cached_age", now.Sub(cached.at).Round(time.Second).String())
			}
			state, metersAt = cached, cached.at
			if g, _ := chooseClaudeResetGrant(cached.status, request.GrantID, now); silent && g != nil {
				if _, read := autoResetReadingsIn(accounts.ProviderClaude, live.windows, live.at)[claudeKind(*g).meter()]; read {
					state.windows, metersAt = live.windows, live.at // of the meter it does speak
				}
			}
		case err != nil:
			response.Error = err.Error()
			response.Windows = live.windows
			return response, http.StatusOK
		default:
			state, metersAt = live, live.at
		}
		over("")
	}
	// The reads may have waited out 429s: judge the grant now.
	now = time.Now()
	response.Status = state.status
	response.StatusSource = state.source
	if state.source == "cache" {
		response.StatusAgeSeconds = int64(time.Since(state.at) / time.Second)
	}
	response.Windows = state.windows
	var resetProfile agentclaude.ResetProfile
	proven := false
	if asks {
		if resetProfile, err = s.readClaudeResetProfile(work, caller, account, pacer); err != nil {
			response.Lost.Why = "the account's organization cannot be read, " + err.Error()
			response.Refusal = earlier.notKnown(response.Lost.Why)
			return response, http.StatusOK
		}
		if earlier.Organization != "" && earlier.Organization != resetProfile.OrganizationUUID {
			// The profile signs in as another account since, and has claimed nothing.
			asks, response.Lost, response.RequestID, response.Unconfirmed = false, nil, "", false
		}
	}
	if asks {
		listing := earlier.claudeListing(ref.sharedAutoResets(), state)
		fate := earlier.fate(listing)
		proven = fate == claimUnused
		switch {
		case fate == claimUsed:
			s.claudeResetFoundUsed(account, state, &response)
			if request.auto == nil {
				s.claimEnds(key, earlier, claimAnswer{landed: true, outcome: "a reading after it shows the reset used", told: caller.Err() == nil,
					after: response.WindowsAfter, read: response.readAfter})
			}
			return response, http.StatusOK
		case proven && state.status != nil && state.status.NextGrantID != "" && state.status.NextGrantID != earlier.Reset:
			// It used nothing, and Anthropic offers another reset now.
			s.claimEnds(key, earlier, claimAnswer{refused: true, outcome: "a reading after it shows the reset unused", told: caller.Err() == nil})
			asks, proven, response.Lost, response.RequestID, response.Unconfirmed = false, false, nil, "", false
		case request.auto != nil && earlier.Reset != request.GrantID:
			response.Refusal = earlier.notKnown("it asked for another reset than this one")
			return response, http.StatusOK
		case proven || request.auto == nil && earlier.sameReset(listing):
			// The same reset, with the same request.
			request.GrantID, request.RequestID = earlier.Reset, earlier.Request
			if proven {
				response.Lost, response.Unconfirmed = nil, false
			}
		case earlier.ended(listing.asked):
			response.Refusal, response.Unconfirmed, response.Lost = earlier.notKnown(endedSince), false, nil
			if request.auto == nil {
				s.claimEnds(key, earlier, claimAnswer{lost: true, outcome: earlier.Outcome, told: caller.Err() == nil})
			}
			return response, http.StatusOK
		default:
			if response.Lost.Why = "Anthropic's usage page does not show the account's saved resets now"; listing.known {
				response.Lost.Why = stillListed("Anthropic's usage page")
			}
			response.Refusal = earlier.notKnown(response.Lost.Why)
			return response, http.StatusOK
		}
	}
	if what := changed(state); what != "" {
		response.Refusal = s.notAsSeen(account, earlier, what)
		return response, http.StatusOK
	}
	if request.check != nil {
		if err := request.check(state.windows, metersAt); err != nil {
			response.Refusal = err.Error()
			return response, http.StatusOK
		}
	}
	if state.status == nil {
		response.Refusal = "Anthropic returned no saved-reset (cedar_ember) block for this account"
		return response, http.StatusOK
	}
	if grant == nil {
		grant, refusal = chooseClaudeResetGrant(state.status, request.GrantID, now)
		if request.lastHour && claudeGrantWaitsOnlyForALimit(state.status, grant, now) {
			refusal = ""
		}
	}
	response.Grant = grant
	if grant != nil {
		left := grant.ResetsLeft
		response.ResetsLeftBefore = &left
	}
	if refusal != "" {
		response.Refusal = refusal
		return response, http.StatusOK
	}
	if resetProfile.OrganizationUUID == "" {
		if resetProfile, err = s.readClaudeResetProfile(work, caller, account, pacer); err != nil {
			response.Refusal = "could not read this account's organization, which the claim is addressed to: " + err.Error()
			return response, http.StatusOK
		}
	}
	response.Organization = resetProfile.OrganizationUUID
	response.AccountEmail = resetProfile.Email
	// Early use is the owner's call (§46.7): reported, never refused.
	response.EarlyUse = !grant.ClearsExhausted(state.status)
	if request.ExpectedOrganization != "" && request.ExpectedOrganization != resetProfile.OrganizationUUID {
		response.Refusal = fmt.Sprintf("the account's login changed: its organization is %s, the caller expected %s; nothing was claimed",
			resetProfile.OrganizationUUID, request.ExpectedOrganization)
		return response, http.StatusOK
	}
	response.Claimable = true
	if dryRun {
		return response, http.StatusOK
	}
	if caller.Err() != nil {
		// The caller left before anything was spent -- a Ctrl-C is a no.
		response.Claimable = false
		response.Refusal = "the caller went away before the claim was sent; nothing was claimed"
		return response, http.StatusOK
	}
	if deadline, ok := caller.Deadline(); ok && time.Until(deadline) < claudeResetClaimReserve {
		// The reads and waits spent the call's time: a claim sent now could
		// be cut off before its answer, and "may have landed" is worse than
		// "try again".
		response.Claimable = false
		response.Refusal = "too little of this call's time was left to send the claim and read its answer; nothing was sent, try again"
		return response, http.StatusOK
	}

	requestID := request.RequestID
	if requestID == "" {
		if requestID, err = agentclaude.NewResetRequestID(); err != nil {
			response.Claimable = false
			response.Error = err.Error()
			return response, http.StatusOK
		}
	}
	response.RequestID, response.Unconfirmed = requestID, false
	goesOut := claimRequest{id: requestID, organization: resetProfile.OrganizationUUID, kind: claudeKind(*grant), reset: grant.ID,
		expiresAt: grant.EndsAt, left: grant.ResetsLeft, backUsed: backUsedOf(accounts.ProviderClaude, claudeKind(*grant), state.windows, now)}
	if asks && !proven {
		goesOut.backUsed = earlier.backUsed()
	}
	var claim agentclaude.ResetClaim
	var claimErr error
	draft := ref.history().startClaim(account, string(grant.Kind()), time.Now())
	for {
		response.ClaimAttempts++
		if s.Logger != nil {
			// Before every POST, at WARN so it survives SUBROUTER_LOG_LEVEL=warn:
			// a claim whose answer is lost can be matched to its retry. Never
			// the token.
			s.Logger.Warn("claude reset claim sending",
				"account", profile.Name, "grant", grant.ID, "grant_label", grant.Label,
				"organization", resetProfile.OrganizationUUID, "early", response.EarlyUse,
				"status_source", state.source, "resets_left_before", grant.ResetsLeft,
				"request_id", requestID, "request_id_reused", asks || response.ClaimAttempts > 1,
				"attempt", response.ClaimAttempts)
		}
		response.Claimed = true
		s.claimGoesOut(account, request.auto, goesOut)
		ref.noteClaudeResetClaimSent(account.ID, time.Now())
		claim, claimErr = agentclaude.ClaimReset(work, ref.client, account.Token, resetProfile.OrganizationUUID, grant.ID, requestID)
		// A 429 touched nothing: wait it out and resend the SAME request_id,
		// inside the call's one bound. The wait ends if the caller leaves.
		if claim.Result != agentclaude.ResetResultRateLimited || !pacer.wait(caller, claim.RetryAfter) {
			break
		}
	}
	response.Result = claim.Result
	response.AnsweredResult = claim.AnsweredResult
	response.Reason = claim.Reason
	response.ResetsLeftAfter = claim.ResetsLeft
	response.Cleared = claim.Cleared
	response.WeeklyResetsAt = claim.WeeklyResetsAt
	response.CooldownUntil = claim.CooldownUntil
	response.HTTPStatus = claim.HTTPStatus
	if claimErr != nil {
		response.Error = claimErr.Error()
	}
	// As Claude Code keeps a request_id: a settled answer ends the claim, one that
	// may have landed stays open, and so does an earlier one after an auth_error,
	// rate_limited or cooldown.
	stands := asks && !proven && !claim.Settled()
	response.Unconfirmed = claim.MayHaveLanded() || stands
	// A reset -- or an unconfirmed answer that says what it cleared, which
	// Claude Code applies too -- drops the marks and reads the account again.
	// No block read before this POST is gone by again (noteClaudeResetClaimSent),
	// so the next call reads live, unless the answer says that it used nothing.
	landed := claim.Result == agentclaude.ResetResultReset || (claim.MayHaveLanded() && len(claim.Cleared) > 0)
	switch {
	case claim.Result == agentclaude.ResetResultReset:
		// Anthropic says it used the reset: the daemon knows what that did to
		// the block it went by and to the meters the claim gave back, before
		// any reading (§102.1).
		s.noteResetClaimed(account, resetClaimed{
			kind: string(grant.Kind()), block: claudeBlockAfterClaim(state.status, grant.ID, time.Now()),
			before: state.windows, beforeAt: state.at, meters: claudeGivenBack(claim.Cleared, grant.Clears, state.windows, state.at),
		})
	case asks && claim.Result == agentclaude.ResetResultAlreadyUsed:
		// By the earlier claim, whose request this was.
		landed = true
		response.Result, response.FoundUsed = agentclaude.ResetResultReset, true
	case claim.Result == agentclaude.ResetResultAlreadyUsed, slices.Contains(resetRefusals, claim.Result):
		ref.keepClaudeResetsAfterRefusal(account.ID, grant.ID, claim.Result == agentclaude.ResetResultAlreadyUsed)
	case claim.MayHaveLanded():
		// One reading now may tell what the answer did not.
		sent := s.autoResetLatchNow(key, nil)
		response.Lost = sent.lost(false)
		var after claudeResetState
		if landed {
			response.WindowsAfter, response.readAfter = s.afterClaudeReset(work, account)
			after = ref.cachedClaudeResetState(account.ID, account.Token)
		} else {
			after, _ = s.readClaudeResetStatus(work, caller, account, time.Time{}, &resetPacer{})
		}
		if after.status != nil && sent.fate(sent.claudeListing(ref.sharedAutoResets(), after)) == claimUsed {
			s.claudeResetFoundUsed(account, after, &response)
		}
	}
	if response.Result == agentclaude.ResetResultReset {
		// While this claim has the lock: whoever waits for that would else ask what became of it.
		ref.sharedAutoResets().claimLanded(key)
	}
	if !response.Unconfirmed && !response.FoundUsed {
		response.Lost = nil
	}
	ref.history().finishClaim(draft, string(claim.Result), landed || response.FoundUsed)
	if landed && !claim.MayHaveLanded() {
		response.WindowsAfter, response.readAfter = s.afterClaudeReset(work, account)
	}
	if request.auto == nil {
		used, record := response.Result == agentclaude.ResetResultReset, s.autoResetLatchNow(key, nil)
		if stands && !claim.MayHaveLanded() {
			record = earlier // this request used nothing, and says nothing about the one before
		}
		s.claimEnds(key, record, claimAnswer{landed: used, refused: !used && !response.Unconfirmed, outcome: "Anthropic answered " + claim.Result,
			told: caller.Err() == nil, after: response.WindowsAfter, read: response.readAfter})
	}
	if s.Logger != nil {
		after := ""
		if claim.ResetsLeft != nil {
			after = fmt.Sprint(*claim.ResetsLeft)
		}
		s.Logger.Warn("claude reset claim",
			"account", profile.Name, "grant", grant.ID, "grant_label", grant.Label,
			"result", claim.Result, "answered_result", claim.AnsweredResult, "reason", claim.Reason,
			"http_status", claim.HTTPStatus, "unconfirmed", response.Unconfirmed, "early", response.EarlyUse,
			"resets_left_before", grant.ResetsLeft, "resets_left_after", after,
			"request_id", requestID, "attempts", response.ClaimAttempts,
			"rate_limit_waited", pacer.waited.String(), "error", response.Error)
	}
	return response, http.StatusOK
}

// afterClaudeReset makes routing see the reset at once: the exhaustion marks
// and admission pauses the limit left behind are dropped, the cached usage
// read and usage-status snapshot are thrown away, and the account is read
// again. The marks go before the read, whatever it gets, so a turn an
// automatic claim sends again in place is not refused by the daemon itself
// (§99). It returns the windows read and how the read went.
func (s Server) afterClaudeReset(ctx context.Context, account accounts.Account) ([]accounts.UsageWindow, resetReadAfter) {
	ref := s.AccountRef
	// Every read that starts after releaseAfterReset is measured after this.
	read := resetReadAfter{asked: time.Now()}
	s.releaseAfterReset(account)
	ref.forgetClaudeResetStatus(account.ID)
	var windows []accounts.UsageWindow
	windows, _, read.measuredAt, read.servedOver, read.err = ref.fetchUsageWindowsCachedReason(withReadAfterClaim(ctx), ref.client, account)
	s.armClaimFollowUp(account, read)
	if read.err != nil {
		if s.Logger != nil {
			s.Logger.Warn("claude reset re-read failed", "account", account.ID, "error", read.err)
		}
		return nil, read
	}
	ref.InvalidateUsageStatusCache()
	return displayClaudeWindows(windows), read
}

// claudeResetFoundUsed answers a claim with state, a reading after it that shows
// its reset used. That reading stands for the one that follows a landed claim, and
// routing and the pool learn of the claim as from an answer (noteResetClaimed).
func (s Server) claudeResetFoundUsed(account accounts.Account, state claudeResetState, response *ClaudeResetResponse) {
	response.Result, response.FoundUsed, response.Unconfirmed = agentclaude.ResetResultReset, true, false
	response.WindowsAfter, response.readAfter = state.windows, resetReadAfter{asked: state.at, measuredAt: state.at}
	info := agentclaude.ResetInfo(state.status, time.Now())
	if info != nil {
		response.ResetsLeftAfter = info.Remaining
	}
	kind := s.autoResetLatchNow(autoResetKey(account), nil).Kind
	var clears []string // the week, when it names nothing
	if kind == string(autoResetKindFable) {
		clears = []string{"seven_day_overage_included"}
	}
	s.noteResetClaimed(account, resetClaimed{kind: kind, block: info, before: state.windows, beforeAt: state.at, meters: claudeGivenBack(nil, clears, state.windows, state.at)})
	s.releaseAfterReset(account)
}

// displayClaudeWindows keeps the meters a person reads (5h, 7d, the model
// weeklies), without the paid-usage reporting window.
func displayClaudeWindows(windows []accounts.UsageWindow) []accounts.UsageWindow {
	out := make([]accounts.UsageWindow, 0, len(windows))
	for _, window := range windows {
		if window.ExtraUsage != nil {
			continue
		}
		out = append(out, window)
	}
	return out
}

// findClaudeResetProfile resolves a profile by name, or by its account email
// when exactly one profile carries it.
func (r *AccountRef) findClaudeResetProfile(name string) (agentclaude.Profile, bool, error) {
	if profile, ok := r.claudeStore.FindProfile(name); ok {
		return profile, true, nil
	}
	if err := r.claudeStore.ProfilesUnknown(); err != nil || !strings.Contains(name, "@") {
		return agentclaude.Profile{}, false, err
	}
	want := strings.ToLower(strings.TrimSpace(name))
	var matches []agentclaude.Profile
	for _, profile := range r.claudeStore.ListProfiles() {
		if claudeProfileEmail(r.claudeStore, profile.Name) == want {
			matches = append(matches, profile)
		}
	}
	switch len(matches) {
	case 0:
		return agentclaude.Profile{}, false, nil
	case 1:
		return matches[0], true, nil
	default:
		names := make([]string, 0, len(matches))
		for _, profile := range matches {
			names = append(names, profile.Name)
		}
		return agentclaude.Profile{}, false, fmt.Errorf("%d Claude profiles sign in as %s (%s); name one", len(matches), name, strings.Join(names, ", "))
	}
}

// chooseClaudeResetGrant picks the grant a claim would spend, or says why
// there is none. Like Claude Code it claims only Anthropic's next_grant_id,
// and only when that grant is usable now, not paused and not expired; a
// caller that names a grant must name that one. It never picks on its own
// among several.
func chooseClaudeResetGrant(status *agentclaude.ResetStatus, grantID string, now time.Time) (*agentclaude.ResetGrant, string) {
	grantByID := func(id string) *agentclaude.ResetGrant {
		for i := range status.Grants {
			if status.Grants[i].ID == id {
				return &status.Grants[i]
			}
		}
		return nil
	}
	next := grantByID(status.NextGrantID)
	// shown is the grant a refusal is about.
	shown := next
	if shown == nil {
		for i := range status.Grants {
			if status.Grants[i].ResetsLeft > 0 && !status.Grants[i].Expired(now) {
				shown = &status.Grants[i]
				break
			}
		}
	}
	if shown == nil && len(status.Grants) > 0 {
		shown = &status.Grants[0]
	}
	if grantID != "" {
		named := grantByID(grantID)
		if named == nil {
			return nil, fmt.Sprintf("this account has no grant %q", grantID)
		}
		shown = named
	}
	if agentclaude.ResetStatusUnread(status) {
		return shown, "Anthropic could not read this account's saved reset right now (ineligible_reason: unavailable); try again in a moment"
	}
	if !status.Eligible {
		reason := status.IneligibleReason
		if reason == "" {
			reason = "none given"
		}
		return shown, "Anthropic says this account is not eligible (ineligible_reason: " + reason + ")"
	}
	if until, ok := agentclaude.ParseResetTime(status.CooldownUntil); ok && now.Before(until) {
		return shown, "Anthropic says resets are cooling down until " + until.UTC().Format(time.RFC3339)
	}
	if next == nil {
		if shown != nil {
			if why := claudeResetGrantUnusable(*shown, status, now); why != "" {
				return shown, why
			}
		}
		if len(status.Grants) == 0 {
			return nil, "this account has no saved reset"
		}
		return shown, "Anthropic offers no reset to claim now (next_grant_id is null)"
	}
	if grantID != "" && grantID != next.ID {
		return shown, fmt.Sprintf("Anthropic offers grant %q next, not %q; only the next grant can be claimed", next.ID, grantID)
	}
	if why := claudeResetGrantUnusable(*next, status, now); why != "" {
		return next, why
	}
	return next, ""
}

// claudeResetGrantUnusable says why a grant cannot be claimed now, or "".
func claudeResetGrantUnusable(grant agentclaude.ResetGrant, status *agentclaude.ResetStatus, now time.Time) string {
	switch {
	case grant.ResetsLeft <= 0:
		return "this account's saved reset is already used"
	case grant.Expired(now):
		return "the saved reset expired " + grant.EndsAt
	case grant.Paused:
		return "Anthropic has paused this saved reset"
	case !grant.UsableNow && grant.UseRequiresLimit && !status.AtLimit:
		return "not usable now: this reset only applies at a usage limit, and the account is not at one"
	case !grant.UsableNow:
		why := "Anthropic says this saved reset is not usable right now"
		if len(grant.Blocking) > 0 {
			why += " (blocking: " + strings.Join(grant.Blocking, ", ") + ")"
		}
		return why
	}
	return ""
}

// claudeResetStatusEntry is what the last answered reading said of one account's
// saved resets, whichever read brought it (PATCHES §171.1). It stands until a
// newer answer says otherwise, a claim goes out, somebody signs in anew, or the
// clock ends a reset. A read that fails and a page that is silent about resets
// say nothing about them.
type claudeResetStatusEntry struct {
	status *agentclaude.ResetStatus
	// windows are the meters the same read carried.
	windows []accounts.UsageWindow
	// login marks the token that read status (claudeResetLoginMark).
	login string
	// at is when the read was sent.
	at time.Time
	// triedAt is when Claude Code's own query was last sent for the account, and
	// inflight that one is under way.
	triedAt  time.Time
	inflight bool
}

// claudeResetLoginMark stands for the token a block was read with, so a claim
// goes by a cached block only for the login it holds now: a profile logged in
// again reads live. A hash, never the token.
func claudeResetLoginMark(token string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
	return hex.EncodeToString(sum[:8])
}

// keepClaudeResetBlocks has what account's login read under the token it was just
// renewed from count under its new one (§169). A token lasts eight hours, so
// without it one renewed while no reading can be had leaves nothing to go by.
func (r *AccountRef) keepClaudeResetBlocks(account accounts.Account) {
	r.claudeResetMu.Lock()
	defer r.claudeResetMu.Unlock()
	if entry, ok := r.claudeResetStatuses[account.ID]; ok && entry.login == claudeResetLoginMark(account.RenewedFrom) {
		entry.login = claudeResetLoginMark(account.Token)
		r.claudeResetStatuses[account.ID] = entry
	}
}

// noteClaudeResetClaimSent records that a claim POST for accountID goes out
// at: every block read before it is outdated (cachedClaudeResetState).
func (r *AccountRef) noteClaudeResetClaimSent(accountID string, at time.Time) {
	r.claudeResetMu.Lock()
	defer r.claudeResetMu.Unlock()
	if r.claudeResetClaimSentAt == nil {
		r.claudeResetClaimSentAt = map[string]time.Time{}
	}
	r.claudeResetClaimSentAt[accountID] = at
}

// keepClaudeResetsAfterRefusal has what was known of accountID's saved resets before
// a claim that used nothing count again, less grantID when somebody else had used that:
// nobody may be able to read the page for hours, and what is left can still be claimed.
// With more than one left only Anthropic says which is next, so then the page has to.
func (r *AccountRef) keepClaudeResetsAfterRefusal(accountID, grantID string, used bool) {
	r.claudeResetMu.Lock()
	defer r.claudeResetMu.Unlock()
	if entry := r.claudeResetStatuses[accountID]; used && entry.status != nil {
		status := *entry.status
		status.NextGrantID = ""
		status.Grants = slices.DeleteFunc(slices.Clone(status.Grants), func(grant agentclaude.ResetGrant) bool { return grant.ID == grantID })
		switch len(status.Grants) {
		case 0:
		case 1:
			status.NextGrantID = status.Grants[0].ID
		default:
			return
		}
		entry.status = &status
		r.claudeResetStatuses[accountID] = entry
	}
	delete(r.claudeResetClaimSentAt, accountID)
}

// knownClaudeResets is what the daemon knows of accountID's saved resets: the last
// answered block, for the login that holds token now. A claim that went out after
// the block was read outdates it, whether it landed or not.
func (r *AccountRef) knownClaudeResets(accountID, token string) (claudeResetStatusEntry, bool) {
	r.claudeResetMu.Lock()
	defer r.claudeResetMu.Unlock()
	entry := r.claudeResetStatuses[accountID]
	return entry, entry.status != nil && entry.login == claudeResetLoginMark(token) && entry.at.After(r.claudeResetClaimSentAt[accountID])
}

// cachedClaudeResetState is what the daemon knows of accountID's saved resets for a
// claim, with the newest meters it has. Zero when it knows nothing: a block that
// Anthropic could not read itself (ineligible_reason "unavailable") is no block.
func (r *AccountRef) cachedClaudeResetState(accountID, token string) claudeResetState {
	known, ok := r.knownClaudeResets(accountID, token)
	if !ok || agentclaude.ResetStatusUnread(known.status) {
		return claudeResetState{}
	}
	state := claudeResetState{status: known.status, windows: known.windows, source: "cache", at: known.at}
	r.usageWindowsMu.Lock()
	entry, read := r.usageWindows[accountID+"\x00"+string(accounts.ProviderClaude)]
	r.usageWindowsMu.Unlock()
	if read && !entry.at.Before(known.at) {
		state.windows = displayClaudeWindows(entry.windows)
	}
	return state
}

// EnableClaudeResetFallback turns on the sweep's fallback read of the saved
// reset (PATCHES §46): when a Claude account's usage read (?cedar_ember=1,
// without skip_spend, which Claude Code itself never sends) comes back with
// no block, the daemon reads the block with Claude Code's own query at most
// once per every for that account, in the background, and publishes it. When
// the sweep's read does carry the block, nothing extra is ever sent.
func (r *AccountRef) EnableClaudeResetFallback(every time.Duration) {
	if r == nil {
		return
	}
	r.claudeResetMu.Lock()
	r.claudeResetFallbackEvery = every
	r.claudeResetMu.Unlock()
}

// keepClaudeResets keeps what a read of accountID with token, sent at started, said
// of its saved resets, and returns that as a row shows it. windows are the meters
// of the same read. A page that is silent about resets, or calls them unavailable,
// takes nothing away that the login's last answer said, and neither does an answer
// older than that one or than the account's last claim.
func (r *AccountRef) keepClaudeResets(accountID, token string, status *agentclaude.ResetStatus, windows []accounts.UsageWindow, started time.Time) *accounts.ComplimentaryResetInfo {
	if status == nil {
		return nil
	}
	r.claudeResetMu.Lock()
	defer r.claudeResetMu.Unlock()
	if r.claudeResetStatuses == nil {
		r.claudeResetStatuses = map[string]claudeResetStatusEntry{}
	}
	entry, login := r.claudeResetStatuses[accountID], claudeResetLoginMark(token)
	held := entry.status != nil && entry.login == login
	if started.After(r.claudeResetClaimSentAt[accountID]) && (!held || !agentclaude.ResetStatusUnread(status) && !started.Before(entry.at)) {
		entry.status, entry.windows, entry.login, entry.at = status, displayClaudeWindows(windows), login, started
		r.claudeResetStatuses[accountID] = entry
	}
	return agentclaude.ResetInfo(status, started)
}

// noteClaudeResetStatus keeps a saved reset read with Claude Code's own query (the
// claim path) as keepClaudeResets does, so the fallback does not read it again.
func (r *AccountRef) noteClaudeResetStatus(accountID, token string, status *agentclaude.ResetStatus, windows []accounts.UsageWindow, started time.Time) {
	r.keepClaudeResets(accountID, token, status, windows, started)
	r.claudeResetMu.Lock()
	defer r.claudeResetMu.Unlock()
	if entry, ok := r.claudeResetStatuses[accountID]; ok {
		entry.triedAt = started
		r.claudeResetStatuses[accountID] = entry
	}
}

// forgetClaudeResetStatus drops what was known of accountID's resets, for a claim
// that used one: the next sweep asks for them at once.
func (r *AccountRef) forgetClaudeResetStatus(accountID string) {
	r.claudeResetMu.Lock()
	defer r.claudeResetMu.Unlock()
	if entry, ok := r.claudeResetStatuses[accountID]; ok {
		r.claudeResetStatuses[accountID] = claudeResetStatusEntry{inflight: entry.inflight}
	}
}

// finishClaudeResetFallback ends one fallback read of id's block, sent at started
// with token, and keeps what it said. One sent before a claim on this account that
// came after it says nothing: the next sweep reads again. A failed one waits the
// interval like a good one. No invalidation: the next sweep publishes the answer,
// and a sweep in flight keeps its snapshot.
func (r *AccountRef) finishClaudeResetFallback(id, token string, started time.Time, usage *agentclaude.UsageResponse, status *agentclaude.ResetStatus, err error) {
	if err == nil {
		r.keepClaudeResets(id, token, status, claudeUsageWindows(usage), started)
	}
	r.claudeResetMu.Lock()
	defer r.claudeResetMu.Unlock()
	if r.claudeResetStatuses == nil {
		r.claudeResetStatuses = map[string]claudeResetStatusEntry{}
	}
	entry := r.claudeResetStatuses[id]
	if entry.inflight, entry.triedAt = false, started; !started.After(r.claudeResetClaimSentAt[id]) {
		entry.triedAt = time.Time{}
	}
	r.claudeResetStatuses[id] = entry
}

// fetchClaudeResetFallback is one read of account's block with Claude Code's
// own query, which the caller marked in flight: the answer is stored for the
// sweep, and a block read after a claim is a reading of it.
func (r *AccountRef) fetchClaudeResetFallback(ctx context.Context, account accounts.Account) error {
	page, started, err := r.readClaudeResets(ctx, account, time.Time{})
	r.finishClaudeResetFallback(account.ID, account.Token, started, page.usage, page.resets, err)
	if err == nil {
		r.noteResetBlockRead(accounts.ProviderClaude, account.ID, agentclaude.ResetInfo(page.resets, started), started, blockReadPathOf(ctx))
	}
	return err
}

// usageReadReset is the saved reset of account as its row and its score show it:
// what the daemon knows, up to claudeResetCacheFallback old, less what the clock has
// ended, or nil. Both the sweep, which publishes it, and the scheduled score
// refresh, which holds the account on it (resetHeldUntil), go by it.
//
// With start, the sweep's, it reads the block with Claude Code's own query in the
// background when the usage page has not said anything of it lately, at most once
// per claudeResetFallbackEvery (EnableClaudeResetFallback). The refresh never sends
// one: the sweep knows a setup token cannot read the reset, and the refresh, which
// does not, would send one an hour per setup token, every one refused (PATCHES
// §56). While a claim on the account waits on a reading, its follow-up reads the
// block instead, at the provider's deadline (§102.2): this read does not wait out
// the provider's hold-off, and after a refusal it waits an hour.
func (r *AccountRef) usageReadReset(account accounts.Account, start bool) *accounts.ComplimentaryResetInfo {
	if r == nil || account.Provider != accounts.ProviderClaude {
		return nil
	}
	known, ok := r.knownClaudeResets(account.ID, account.Token)
	age := time.Since(known.at)
	if start && !(ok && age < usageWindowsTTL) && strings.TrimSpace(account.Token) != "" && !r.claimFollowUpArmed(accounts.ProviderClaude, account.ID) {
		r.startClaudeResetFallback(account)
	}
	if !ok || age >= claudeResetCacheFallback {
		return nil
	}
	info := agentclaude.ResetInfo(known.status, time.Now())
	if age > time.Hour {
		info.ReadAt = rfc3339(known.at)
	}
	return info
}

// startClaudeResetFallback starts a background read of account's block, unless one
// is under way or was sent less than the fallback interval ago.
func (r *AccountRef) startClaudeResetFallback(account accounts.Account) {
	r.claudeResetMu.Lock()
	defer r.claudeResetMu.Unlock()
	entry := r.claudeResetStatuses[account.ID]
	if r.claudeResetFallbackEvery <= 0 || entry.inflight || time.Since(entry.triedAt) < r.claudeResetFallbackEvery {
		return
	}
	if r.claudeResetStatuses == nil {
		r.claudeResetStatuses = map[string]claudeResetStatusEntry{}
	}
	entry.inflight = true
	r.claudeResetStatuses[account.ID] = entry
	go func() {
		ctx, cancel := context.WithTimeout(withBlockReadPath(context.Background(), readByFallback), accounts.UsagePageTimeout)
		defer cancel()
		_ = r.fetchClaudeResetFallback(ctx, account)
	}()
}

// resetHeldUntil is the ResetHeldUntil of a score built from a fresh usage read,
// given the saved reset that read stands for (info) and the score it replaces
// (seed), so that the expiry of a reset is known while its block cannot be read
// (autoResetNextFor).
//
// A Known cedar_ember reading decides. An Available reading holds the account
// until its WeekHeldUntil, the soonest expiry among the live grants that
// clear the general week, when that parses and lies ahead; anything else it
// says -- consumed, expired, ineligible, an expiry that does not parse, or
// only grants that clear the Fable limit -- is no hold.
//
// A reading that knows nothing carries the seed's hold: nil (no block, the
// fallback not back yet or failed) and Known false (Anthropic's
// "unavailable", a setup token), and the fallback can stay empty for an hour. The
// carried hold is an absolute expiry, so it ends on its own, and the forced
// re-read after a claim (afterClaudeReset) is a Known reading that clears it. Any
// other Source -- Codex's reset credits fill the same struct -- is not this
// program and holds nothing.
func resetHeldUntil(info *accounts.ComplimentaryResetInfo, seed selectacct.Score, now time.Time) time.Time {
	if info == nil {
		return seed.ResetHeldUntil
	}
	if info.Source != agentclaude.ResetProgram {
		return time.Time{}
	}
	if !info.Known {
		return seed.ResetHeldUntil
	}
	if !info.Available {
		return time.Time{}
	}
	expires, ok := agentclaude.ParseResetTime(info.WeekHeldUntil)
	if !ok || !expires.After(now) {
		return time.Time{}
	}
	return expires
}

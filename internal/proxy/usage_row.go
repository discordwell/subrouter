package proxy

import (
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

type AccountUsageStatus struct {
	AccountStatus
	// SweepCut marks a row the sweep's own clock ran out on before it was
	// measured this pass. Published explicitly and preserved through the
	// last-good backfill below, because the backfill otherwise rewrites a
	// cut row into one that looks merely stale -- the same shape as a
	// just-restarted peer -- and a reader can no longer tell "not looked at"
	// from "looked at, nothing fresh". Rows with it set are unmeasured, not
	// dead and not empty.
	SweepCut          bool       `json:"sweep_cut,omitempty"`
	Active            bool       `json:"active,omitempty"`
	KeyFingerprint    string     `json:"key_fingerprint,omitempty"`
	AssignedSessions  int        `json:"assigned_sessions,omitempty"`
	ActiveSessions    int        `json:"active_sessions,omitempty"`
	RecentSessions    int        `json:"recent_sessions,omitempty"`
	FirstSessionAt    *time.Time `json:"first_session_at,omitempty"`
	LastSessionAt     *time.Time `json:"last_session_at,omitempty"`
	SessionsKnown     bool       `json:"sessions_known,omitempty"`
	PlanType          string     `json:"plan_type,omitempty"`
	ProviderHealth    string     `json:"provider_health,omitempty"`
	ProviderModels    *int       `json:"provider_models,omitempty"`
	ProviderEndpoints []string   `json:"provider_endpoints,omitempty"`
	QuotaStatus       string     `json:"quota_status,omitempty"`
	// UsageThrottled means the provider's telemetry endpoint declined this
	// observation with a transient 429. It says nothing about account quota and
	// must never be used as a quota exhaustion decision.
	UsageThrottled     bool                             `json:"usage_throttled,omitempty"`
	AccountIdentity    string                           `json:"account_identity,omitempty"`
	QuotaUsageKnown    bool                             `json:"quota_usage_known,omitempty"`
	Windows            []accounts.UsageWindow           `json:"windows,omitempty"`
	Normalized         *NormalizedUsage                 `json:"normalized,omitempty"`
	Credits            *accounts.CreditsInfo            `json:"credits,omitempty"`
	ComplimentaryReset *accounts.ComplimentaryResetInfo `json:"complimentary_reset,omitempty"`
	ExtraUsage         *accounts.ExtraUsageInfo         `json:"extra_usage,omitempty"`
	// WeeklyCooked is this server's own verdict, from the same rule the
	// reset endpoint uses, so clients never have to re-derive it from Windows.
	WeeklyCooked       bool   `json:"weekly_cooked,omitempty"`
	WeeklyCookedWindow string `json:"weekly_cooked_window,omitempty"`
	// CostTier is the Claude cost tier this account is spent in ("plan",
	// "api-credits", "extra-usage"; see ClaudeCostOrder), and CostTierRank
	// its position in that order. CreditsExhaustedUntil is set while an API
	// key with a spent credit balance is held out of routing.
	CostTier              string    `json:"cost_tier,omitempty"`
	CostTierRank          int       `json:"cost_tier_rank,omitempty"`
	CreditsExhaustedUntil time.Time `json:"credits_exhausted_until,omitzero"`
	// Credit is a Claude API key's grant, metered spend, expiry, and pace.
	Credit *ClaudeCreditStatus `json:"credit,omitempty"`
	// RevokedSince is when Anthropic first answered this Claude OAuth
	// credential with "has been revoked"; the account is out of routing
	// until it is re-added.
	RevokedSince time.Time `json:"revoked_since,omitzero"`
	// RevokedKind names the death: "revoked" (401 token revoked) or
	// "org_oauth_disallowed" (403, OAuth no longer allowed for the org).
	RevokedKind string `json:"revoked_kind,omitempty"`
	// LoginEndsAt is the latest a Claude login ends (PATCHES §159), absent
	// when nobody said.
	LoginEndsAt time.Time `json:"login_ends_at,omitzero"`
	// ResetAdvice is set when the reset-credit spender, running in warn
	// mode, would redeem a credit on this account now (see
	// --reset-credit-autospend).
	ResetAdvice *ResetCreditAdvice `json:"reset_advice,omitempty"`
	// AutoReset is this daemon's automatic resets for one of its own
	// accounts (PATCHES §93.3): the mode, the owner's condition, a claim in
	// flight and the last decision.
	AutoReset *AutoResetStatus `json:"auto_reset,omitempty"`
	// WouldChoose is the choice this daemon would publish for one of its own
	// accounts in real mode, published in shadow mode (PATCHES §95.1). Outside
	// normalized, so nothing ranks on it.
	WouldChoose *selectacct.ResetChoice `json:"would_choose,omitempty"`
	// Serving is whether this daemon serves its own Codex record, and
	// NotServingReason why not (accounts.CodexServingCheck). Absent on every
	// other row.
	Serving          *bool                        `json:"serving,omitempty"`
	NotServingReason accounts.CodexServingRefusal `json:"not_serving_reason,omitempty"`
	// LoginUnusable is what keeps the account's login from working, from the
	// turn or the renewal that met it.
	LoginUnusable string `json:"login_unusable,omitempty"`
	// MeasuredWindows is the meters as they were read, while a mark of this
	// daemon stands among Windows as a spent one
	// (withRequestTimeExhaustionWindows). [] is an account with no reading.
	MeasuredWindows []accounts.UsageWindow `json:"measured_windows,omitzero"`
	// UsageFresh is an internal signal used to decide whether a live fetch
	// succeeded. UsageFetchedAt is the time represented by Windows and is
	// exposed so clients can distinguish a last-known-good fallback from a
	// current provider observation.
	UsageFresh            bool      `json:"-"`
	AccountWideUsageFresh bool      `json:"-"`
	UsageFetchedAt        time.Time `json:"usage_fetched_at,omitzero"`
	// UsageMeasuredAt is when a UsageFresh row's windows were read upstream
	// (fetchUsageWindowsCachedReason's measuredAt). The 30 s sweep cache
	// republishes the row on every usage-status read, so the score built from
	// it must say how old its reading is (Score.MeasuredAt, PATCHES.md §29).
	UsageMeasuredAt time.Time `json:"-"`
	// CredentialRefused is another internal signal: this pass's error is a
	// terminal credential verdict (isTerminalCredentialError), such as the
	// Codex store's isolation gate refusing the record, and not a transient
	// failure, so the last-good backfill leaves the row as it is.
	CredentialRefused bool `json:"-"`
	// LoginWorkedAt is the last good reading of an account whose login is refused now.
	LoginWorkedAt time.Time `json:"login_worked_at,omitzero"`
	// CapacityMarks is a Codex account's live capacity marks, one per
	// (model, tier) pool; omitted when it has none.
	CapacityMarks []AccountCapacityMark `json:"capacity_marks,omitempty"`
	// Resets is every saved reset the account holds, one entry per kind and
	// expiry (withHeldResets, PATCHES §91.1). [] is a reading that holds
	// none; absent is no reading, as complimentary_reset's absence is.
	Resets []accounts.HeldReset `json:"resets,omitzero"`
	// ResetsFromClaim marks complimentary_reset and resets as the block the
	// account's last landed claim left, the reset it used counted as used,
	// and not a reading (PATCHES §102.1). Absent once a reading replaced it.
	ResetsFromClaim bool `json:"resets_from_claim,omitempty"`
	// NotReadSinceClaim names each meter (its window's name) the account's
	// last landed claim gave back that no figure measured after the claim
	// shows yet (PATCHES §102.1).
	NotReadSinceClaim []string `json:"not_read_since_claim,omitempty"`
	// Burn is how fast this daemon's own account spends each meter, from its
	// usage history (PATCHES §92.2). Outside normalized: a peer shows it and
	// ranks on nothing in it. Absent with the history off or no series.
	Burn UsageBurn `json:"burn,omitempty"`
	// SessionBurn is what a running session spends an hour on this daemon's own
	// account, in weeks of the provider's standard plan (PATCHES §156). A peer
	// counts by it how many sessions the account can pay for, and by
	// budget.DefaultBurn where it is absent.
	SessionBurn float64 `json:"session_burn,omitempty"`
	// SessionHours is how long one that runs there now is expected to go on. A peer
	// counts by it too.
	SessionHours float64 `json:"session_hours,omitempty"`
	// SessionCap is the most sessions this daemon lets on its own account now
	// (sessionCapsAt), which a peer holds to as well. Absent for no such limit.
	SessionCap int `json:"session_cap,omitempty"`
	// ResetNext is whether this daemon uses the next reset of its own account as
	// soon as the week is spent (budget.Choose). A peer goes by it, and an older
	// daemon's absence is a no.
	ResetNext bool `json:"reset_next,omitempty"`
	// First is the wish of somebody who put the account first (FirstPath). A peer
	// goes by it, and by its own clock.
	First *First `json:"first,omitempty"`
	// Tokenomics is what this daemon's own account spent by token kind over
	// 24 hours and 7 days, at API list prices, beside its meters' rise
	// (PATCHES §119). Outside normalized, like burn. Absent with the token
	// recorder off.
	Tokenomics AccountTokenomics `json:"tokenomics,omitempty"`
}

// NormalizedUsage is the provider-independent view of an account's capacity, as
// the scheduler computes it for routing.
//
// `Windows` above is raw provider vocabulary: claude reports 5h/7d, codex
// reports primary/<model>/primary/reached, and nothing guarantees a future
// provider reuses either. A consumer that reads windows directly must therefore
// hardcode that mapping, and the failure mode when it is wrong is silent --
// looking up "7d" on a codex account yields no window, which reads as no data,
// which renders as exhausted. Untouched accounts get reported as spent.
//
// These fields let a consumer answer "how much is left, and when does it roll"
// without knowing any provider's vocabulary.
type NormalizedUsage struct {
	// Headroom is the bottleneck fraction remaining across all binding
	// windows, 0..1 (not a percentage).
	Headroom float64 `json:"headroom"`
	// ShortHeadroom is the short-window (session) fraction remaining, 0..1.
	ShortHeadroom       float64 `json:"short_headroom"`
	SecondsToShortReset int64   `json:"seconds_to_short_reset,omitempty"`
	// ShortWindowSeconds is the LENGTH of the short window, not how much is
	// left. Published because eligibility is a burn RATE, and a consumer
	// holding only the level and the reset cannot compute one -- 20% left
	// means opposite things four hours and four minutes before a refill. A
	// peer that omits it reads as unknown timing, which admits the account on
	// the exhaustion floor rather than inventing a threshold.
	ShortWindowSeconds int64 `json:"short_window_seconds,omitempty"`
	// WeeklyHeadroom is the spendable weekly fraction for this traffic class:
	// the measured week less this daemon's live debit and, with the Fable
	// reservation on (SUBROUTER_FABLE_RESERVATION=1, PATCHES §57; off by
	// default since 2026-10-15), less that reservation for a non-fable pool.
	// Zero on codex scores, where weekly pacing does not apply.
	//
	// 🔴 It is NOT "how much of the week is left", and reading it that way has
	// produced a wrong answer twice, both with the reservation on: an account
	// 3% spent published 0.50 here (both meters full, reservation at full
	// strength), and a 25%-remaining account publishes 0.125. The raw
	// bottleneck is `headroom`; this is what a non-fable request may actually
	// draw. With the reservation on the two differ by a reservation that
	// decays to zero across the last 24h before the roll, so they also
	// converge over time, which makes the discrepancy look like drift rather
	// than definition.
	WeeklyHeadroom       float64 `json:"weekly_headroom,omitempty"`
	SecondsToWeeklyReset int64   `json:"seconds_to_weekly_reset,omitempty"`
	// SecondsToHeldWeekResetExpiry is how long the account's unclaimed saved
	// reset that clears the general week (cedar_ember) has left, published
	// while this daemon ranks the account on it (Score.HoldsReset, PATCHES
	// §56, §64): a peer ranks it at selectacct.ResetHoldPreferenceRatio until
	// then. A grant that clears only the Fable limit holds nothing and
	// publishes nothing. Counted from now like the weekly roll, so the two
	// daemons' clocks need not agree. Absent is no hold -- none held, none
	// read, the switch off here -- and the peer ranks the account at 1x. Its
	// early burndown is not derived from this: that arrives in
	// new_session. Top level only: the hold is the account's, and a peer reads
	// a pool entry with its account's (inheritPeerAccountFacts).
	SecondsToHeldWeekResetExpiry *float64 `json:"seconds_to_held_week_reset_expiry,omitempty"`
	// SecondsToHeldResetExpiry is the same value under the key daemons from
	// before §64 read, so they keep the 2x for a week reset. A reader takes
	// it only from a body without the week key (heldWeekResetSeconds): an
	// owner from before §64 publishes it for a Fable-only grant too.
	SecondsToHeldResetExpiry *float64 `json:"seconds_to_held_reset_expiry,omitempty"`
	// Pools answers "can this account serve THIS traffic class" per quota pool
	// (claudefable, plus claudeopus / claudesonnet only when Anthropic reports
	// those buckets -- a model with no limit of its own gets no pool, PATCHES
	// §24), keyed as selectacct.ModelKey normalizes the upstream window's
	// Feature.
	//
	// Published because the scheduler already computes every one of these --
	// ScoreFromLimitWindows builds a per-pool Score for each model-specific
	// window and routing picks among them via ForModel -- and collapsing them
	// into one scalar on the way out left consumers unable to answer the
	// question routing answers internally. "Is this account usable" has a
	// different answer for opus than for fable whenever the two meters diverge,
	// which on this pool is most of the time: accounts often sit at
	// 100% weekly with a completely full 5h window.
	//
	// Entries never carry their own Pools; the nesting is exactly one deep.
	Pools map[string]*NormalizedUsage `json:"pools,omitempty"`
	// FableWeekSpent is the used fraction, 0..1, of the account's own Fable
	// weekly meter (Score.FableSpent, PATCHES §65): a peer ranks an Opus or
	// Sonnet turn on it with selectacct's FableSpentFactor. A measurement,
	// published whatever this daemon's SUBROUTER_FABLE_SPENT_PREFERENCE says;
	// the reader's switch decides. Absent is 0 -- untouched, unknown, or a
	// daemon from before §65 -- and ranks at 1x. Top level only: the meter is
	// the account's, and a peer reads a pool entry with its account's
	// (inheritPeerAccountFacts).
	FableWeekSpent float64 `json:"fable_week_spent,omitempty"`
	// FableWeekHold is the share of the account's week its unspent Fable meter
	// still needs (Score.FableWeekHold, PATCHES §118): an Opus or Sonnet turn
	// has room only above the owner's reserve plus this share. Whether the
	// account is at or under that line now is new_session.fable_held, the
	// owner's call. Published for display, with this daemon's switch on.
	// Absent is no hold: no Fable meter, an unread or spent one, the switch
	// off, or a daemon from before §118. Top level only: a peer reads a pool
	// entry with its account's (inheritPeerAccountFacts).
	FableWeekHold float64 `json:"fable_week_hold,omitempty"`
	// WeeklyUnstarted is Score.WeeklyUnstarted: the binding weekly window's
	// reading gives its whole length as left, so the next new session goes
	// here first to start its clock (PATCHES §86). A peer ranks the account
	// on it with its own switch. Published as read, whatever this daemon's
	// switch and start marks say: the deciding daemon keeps its own marks.
	// Absent is false -- a running week, no weekly window, or a daemon from
	// before §86. A pool entry carries its own pool's week.
	WeeklyUnstarted bool `json:"weekly_unstarted,omitempty"`
	// SelfStart is this daemon's own turns on the account while its week
	// still reads unstarted (PATCHES §90.2): when it sent the last one, and
	// how many it has sent in a row. Absent is none since the week last read
	// as running, a week that runs, or a daemon from before §90. A peer shows
	// it on its board and ranks on nothing in it: the deciding daemon keeps
	// its own start marks (§86.2). Top level only: the turn starts the
	// account's binding week, not a quota pool's.
	SelfStart *SelfStartSent `json:"self_start,omitempty"`
	// ResetChoice is the holder's choice to run this account to its limit
	// for its next saved reset (PATCHES §95.1), published by the daemon that
	// holds the account in real mode only, for every daemon that ranks the
	// account to honour (§95.2). Absent is not chosen, or a daemon from
	// before §95. Top level only: the choice is the account's, and its meter
	// says which pools it covers.
	ResetChoice *selectacct.ResetChoice `json:"reset_choice,omitempty"`
	// Fresh distinguishes a score computed from a current usage fetch from one
	// carried forward as a seed after a failed fetch. A stale reading is still
	// the scheduler's working belief, but it is not evidence.
	Fresh bool `json:"fresh"`
	// Usable is the ROUTER'S OWN verdict on whether it would start a new
	// session here. Published so no consumer has to reconstruct it.
	//
	// Every tool that reconstructed it eventually disagreed with the router:
	// cmd/subrouter and internal/proxy each kept a `>= 0.40` copy, two Python
	// tools kept a third, and the dashboard printed "0/6 above
	// floor" for a pool the daemon was routing to happily. Eligibility is a
	// burn rate over a window whose length the consumer may not even receive,
	// so reconstructing it is guesswork with extra steps.
	Usable bool `json:"usable"`
	// NewSession is this daemon's own verdict on a PEER placing a new session
	// on this account now (selectacct.NewSessionVerdict, PATCHES §31). Computed
	// by the selection scheduler -- live session counts, reserves, live debits
	// -- because those are exactly what a peer cannot see. A pointer so an old
	// daemon's absence reads as "no verdict", never as "ineligible".
	NewSession *selectacct.NewSessionVerdict `json:"new_session,omitempty"`
}

// withNormalizedUsage attaches the scheduler's normalized score to each status.
// normalizedFromScore is the ONE conversion from a scheduler score to published
// usage. Base scores and per-pool scores go through it identically, so a pool
// entry can never come to mean something subtly different from the top level --
// which is the drift this daemon has already been bitten by four separate times
// (eligibility reimplemented in four places, each eventually disagreeing with
// the router).
func normalizedFromScore(score selectacct.Score, now time.Time) NormalizedUsage {
	normalized := NormalizedUsage{
		Usable:              score.UsableForNewSession(),
		Headroom:            score.Headroom,
		ShortHeadroom:       score.ShortHeadroom,
		SecondsToShortReset: score.ShortResetAfterSeconds,
		ShortWindowSeconds:  score.ShortWindowSeconds,
		WeeklyHeadroom:      score.WeeklyHeadroom,
		Fresh:               score.Fresh,
		FableWeekSpent:      score.FableSpent,
		WeeklyUnstarted:     score.WeeklyUnstarted,
	}
	if selectacct.FableWeekHoldOn() {
		normalized.FableWeekHold = score.FableWeekHold
	}
	if !score.WeeklyResetAt.IsZero() {
		if remaining := score.WeeklyResetAt.Sub(now); remaining > 0 {
			normalized.SecondsToWeeklyReset = int64(remaining.Seconds())
		}
	}
	if score.HoldsReset(now) {
		seconds := score.ResetHeldUntil.Sub(now).Seconds()
		normalized.SecondsToHeldWeekResetExpiry = &seconds
		normalized.SecondsToHeldResetExpiry = &seconds
	}
	return normalized
}

// The input slice may be owned by AccountRef, so the result is a copy.
func (s Server) withNormalizedUsage(statuses []AccountUsageStatus) []AccountUsageStatus {
	scheduler := s.scheduler()
	selfStarts := s.AccountRef.sharedSelfStarts()
	now := time.Now()
	out := s.withSessionFigures(statuses, now)
	for i := range out {
		// LookupScore, not ScoreFor: the latter substitutes a fully-healthy
		// default for an unknown account, which as published output would
		// assert capacity nobody measured. Omitted means unknown.
		score, ok := scheduler.LookupScore(out[i].Provider, out[i].ID)
		if !ok {
			continue
		}
		normalized := normalizedFromScore(score, now)
		if normalized.WeeklyUnstarted {
			normalized.SelfStart = selfStarts.sent(selectacct.ScoreKey(schedulerAccountProvider(out[i].Provider), out[i].ID))
		}
		// One level of nesting only. A pool's own ModelScores is empty by
		// construction (scoreFromLimitWindows builds each from a single filtered
		// window set), but building them through the same helper means a future
		// change there cannot quietly produce an unbounded structure here.
		for key, modelScore := range score.ModelScores {
			// A pool is a slice of its account's usage reading, not a reading
			// of its own, and the scheduler stamps Fresh on the account score
			// only. Published as the sub-score's own false, every measured
			// pool read stale, and a peer dropped the row (PATCHES §52).
			modelScore.Fresh = score.Fresh
			// The reset hold is deliberately NOT copied the same way: it is
			// set on the account score only and published once, at the top
			// level, where a peer's inheritPeerAccountFacts reads it for every
			// pool (PATCHES §56).
			pool := normalizedFromScore(modelScore, now)
			pool.Pools = nil
			if normalized.Pools == nil {
				normalized.Pools = make(map[string]*NormalizedUsage, len(score.ModelScores))
			}
			normalized.Pools[key] = &pool
		}
		out[i].Normalized = &normalized
	}
	return out
}

// withWeeklyCooked fills each status's WeeklyCooked verdict from its windows,
// and re-anchors ResetAfterSeconds to now so clients that predate ResetAt do
// not see resets late by the age of a cached reading. The input may be the
// shared cached snapshot, so it is copied, not mutated.
func withWeeklyCooked(statuses []AccountUsageStatus) []AccountUsageStatus {
	now := time.Now()
	out := append([]AccountUsageStatus(nil), statuses...)
	for i := range out {
		out[i].Windows = accounts.ResetsAsOf(out[i].Windows, now)
		window, cooked := accounts.WeeklyCookedWindow(out[i].Windows)
		out[i].WeeklyCooked = cooked
		out[i].WeeklyCookedWindow = ""
		if cooked {
			out[i].WeeklyCookedWindow = window.Name
		}
	}
	return out
}

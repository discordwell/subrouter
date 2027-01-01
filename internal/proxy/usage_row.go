package proxy

import (
	"cmp"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/models"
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
	SweepCut         bool   `json:"sweep_cut,omitempty"`
	Active           bool   `json:"active,omitempty"`
	KeyFingerprint   string `json:"key_fingerprint,omitempty"`
	AssignedSessions int    `json:"assigned_sessions,omitempty"`
	// ActiveSessions is those with a turn under way, and RecentSessions those
	// used within a day.
	ActiveSessions    int       `json:"active_sessions,omitempty"`
	RecentSessions    int       `json:"recent_sessions,omitempty"`
	FirstSessionAt    time.Time `json:"first_session_at,omitzero"`
	LastSessionAt     time.Time `json:"last_session_at,omitzero"`
	SessionsKnown     bool      `json:"sessions_known,omitempty"`
	PlanType          string    `json:"plan_type,omitempty"`
	ProviderHealth    string    `json:"provider_health,omitempty"`
	ProviderModels    *int      `json:"provider_models,omitempty"`
	ProviderEndpoints []string  `json:"provider_endpoints,omitempty"`
	QuotaStatus       string    `json:"quota_status,omitempty"`
	// UsageThrottled means the provider's telemetry endpoint declined this
	// observation with a transient 429. It says nothing about account quota and
	// must never be used as a quota exhaustion decision.
	UsageThrottled  bool                   `json:"usage_throttled,omitempty"`
	AccountIdentity string                 `json:"account_identity,omitempty"`
	QuotaUsageKnown bool                   `json:"quota_usage_known,omitempty"`
	Windows         []accounts.UsageWindow `json:"windows,omitempty"`
	// WeeklyCooked is that the week of the whole account is spent, by the
	// window of this name.
	WeeklyCooked       bool                             `json:"weekly_cooked,omitempty"`
	WeeklyCookedWindow string                           `json:"weekly_cooked_window,omitempty"`
	Normalized         *NormalizedUsage                 `json:"normalized,omitempty"`
	Credits            *accounts.CreditsInfo            `json:"credits,omitempty"`
	ComplimentaryReset *accounts.ComplimentaryResetInfo `json:"complimentary_reset,omitempty"`
	ExtraUsage         *accounts.ExtraUsageInfo         `json:"extra_usage,omitempty"`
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
	// Owner is whose login a Claude account of this daemon has, as far as that is known.
	Owner agentclaude.LoginOwner `json:"owner,omitzero"`
	// AutoReset is this daemon's automatic resets for one of its own
	// accounts (PATCHES §93.3): the mode, the owner's condition, a claim in
	// flight and the last decision.
	AutoReset *AutoResetStatus `json:"auto_reset,omitempty"`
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
	// usage history (PATCHES §92.2). A peer shows it, and knows by it how short
	// Fable runs in the pool. Absent with the history off or no series.
	Burn UsageBurn `json:"burn,omitempty"`
	// SessionBurn is what a running session spends an hour on this daemon's own
	// account, in weeks of the provider's standard plan (PATCHES §156). A peer
	// counts by it how many sessions the account can pay for, and by
	// budget.DefaultBurn where it is absent.
	SessionBurn float64 `json:"session_burn,omitempty"`
	// Keeps is the share of the week that the account's owner holds back now, which a
	// peer takes off what the account has.
	Keeps float64 `json:"keeps,omitempty"`
	// Last is whether its owner has it go last (budget.Offer.Last).
	Last bool `json:"last,omitempty"`
	// scarce is how far each model runs short in the pool of the daemon that reads the
	// row (Scarcity).
	scarce map[string]float64
	// SessionHours is how long one that runs there now is expected to go on. A peer
	// counts by it too.
	SessionHours float64 `json:"session_hours,omitempty"`
	// SessionCap is the most sessions this daemon lets on its own account now
	// (mostSessions), which a peer holds to as well. Absent on Codex.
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

// showRefusal puts on the row why its login does not work.
func (row *AccountUsageStatus) showRefusal(refusal loginRefusal) {
	words := "the provider answered 401 Unauthorized to a turn"
	if refusal.cause != nil {
		words = refusal.cause.Error()
	}
	switch kind := loginKinds[refusal.Kind]; {
	case kind.spent:
		row.AuthValid, row.Error, row.LoginUnusable = false, cmp.Or(row.Error, words), words
	case kind.again == never:
		row.AuthValid, row.RevokedSince, row.RevokedKind = false, refusal.FirstSeen, string(refusal.Kind)
	default:
		row.LoginUnusable = words
	}
	row.CredentialRefused = row.CredentialRefused || !row.AuthValid
}

// notRenewed is the row of an account whose login could not be renewed.
func (row *AccountUsageStatus) notRenewed(err error) {
	row.AuthValid, row.Error, row.CredentialRefused = false, err.Error(), isTerminalCredentialError(err)
	if refreshReachedNoVerdict(err) {
		row.AuthChecked, row.SweepCut = false, true
	}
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
	// WeeklyHeadroom is what is left of the week for this traffic class.
	WeeklyHeadroom       float64 `json:"weekly_headroom,omitempty"`
	SecondsToWeeklyReset int64   `json:"seconds_to_weekly_reset,omitempty"`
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
	// weekly meter. Absent is 0: untouched, unknown, or rolled since. Top level
	// only: the meter is the account's.
	FableWeekSpent float64 `json:"fable_week_spent,omitempty"`
	// WeeklyUnstarted is Score.WeeklyUnstarted: the binding weekly window's
	// reading gives its whole length as left, so the next new session goes
	// here first to start its clock. Absent is false. A pool entry carries its own
	// pool's week.
	WeeklyUnstarted bool `json:"weekly_unstarted,omitempty"`
	// SelfStart is this daemon's own turns on the account while its week
	// still reads unstarted (PATCHES §90.2): when it sent the last one, and
	// how many it has sent in a row. Absent is none since the week last read
	// as running, or a week that runs. A peer shows it on its board and ranks on
	// nothing in it. Top level only: the turn starts the account's binding week,
	// not a quota pool's.
	SelfStart *SelfStartSent `json:"self_start,omitempty"`
	// Fresh distinguishes a score computed from a current usage fetch from one
	// carried forward as a seed after a failed fetch. A stale reading is still
	// the scheduler's working belief, but it is not evidence.
	Fresh bool `json:"fresh"`
	// Usable is NewSession in one word: whether the router starts one more session
	// here, if only because no other account has room. Without a verdict, as on an
	// API key's row, it is what the reading alone says.
	Usable bool `json:"usable"`
	// NewSession is this daemon's own verdict on a PEER placing a new session
	// on this account now (selectacct.NewSessionVerdict, PATCHES §31). Computed
	// by the selection scheduler -- live session counts, reserves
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
		WeeklyUnstarted:     score.WeeklyUnstarted,
	}
	if !score.WeeklyResetAt.IsZero() {
		if remaining := score.WeeklyResetAt.Sub(now); remaining > 0 {
			normalized.SecondsToWeeklyReset = int64(remaining.Seconds())
		}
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
		measured := out[i].MeasuredWindows
		if measured == nil {
			measured = out[i].Windows
		}
		for _, window := range measured {
			if family, _ := models.WithWindow(window.Name); family.Name == models.Fable && (window.ResetAt.IsZero() || window.ResetAt.After(now)) {
				normalized.FableWeekSpent = clampFraction(window.UsedPercent / 100)
			}
		}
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

// withResetsAsOfNow re-anchors ResetAfterSeconds to now so clients that predate ResetAt do
// not see resets late by the age of a cached reading. The input may be the
// shared cached snapshot, so it is copied, not mutated.
func withResetsAsOfNow(statuses []AccountUsageStatus) []AccountUsageStatus {
	now := time.Now()
	out := append([]AccountUsageStatus(nil), statuses...)
	for i := range out {
		out[i].Windows = accounts.ResetsAsOf(out[i].Windows, now)
	}
	return out
}

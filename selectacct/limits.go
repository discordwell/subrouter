package selectacct

import (
	"maps"
	"slices"
	"strings"
	"time"
)

type LimitWindow struct {
	Name               string
	UsedPercent        float64
	LimitWindowSeconds int64
	ResetAfterSeconds  int64
	// ResetAt is the absolute reset time when the upstream reported one; zero
	// means unknown. It feeds ExhaustionClearsAt (upstream #530), and a window
	// whose ResetAt has already passed is a reading from before its reset: it
	// is skipped when scoring (liveWindow), so a stale 100% cannot keep the
	// account cooked past the reset (upstream 4e80ede7).
	ResetAt time.Time
	// Feature is the upstream limit_name of the model-specific quota pool this
	// window belongs to (e.g. "GPT-5.3-Codex-Spark"); empty for account-wide
	// windows.
	Feature string
	// SpendCap marks a billed spend cap -- a usage-based Codex seat's
	// spend_control (PATCHES.md §42) -- rather than a quota that expires. It
	// gates Headroom like any window, but it is never the weekly binding:
	// unspent cap is money not spent, not budget forfeited at a roll.
	SpendCap bool
}

// ScoreFromLimitWindows computes an account's base score from its account-wide
// windows, plus a per-feature score for every model-specific quota pool present
// in the windows. Model-specific windows are excluded from the base score so a
// request for a regular model is not penalized by an unrelated pool's usage, and
// a request for a metered model (e.g. Spark) is scored only against its own pool.
// This is fully general: any additional rate limit the upstream reports becomes
// its own pool, keyed by the limit name, with no per-model special cases.
func ScoreFromLimitWindows(accountID string, sessions int, windows []LimitWindow) Score {
	return ScoreFromLimitWindowsAt(accountID, sessions, windows, time.Now())
}

// ScoreFromLimitWindowsAt anchors the weekly reset deadlines to the supplied
// clock; the windows' ResetAfterSeconds are durations relative to it.
func ScoreFromLimitWindowsAt(accountID string, sessions int, windows []LimitWindow, now time.Time) Score {
	claude := claudeFamily(windows)
	base := scoreFromLimitWindows(accountID, sessions, filterWindowsByModelKey(windows, ""), claude, now)
	var modelScores map[string]Score
	for _, key := range distinctModelKeys(windows) {
		if modelScores == nil {
			modelScores = make(map[string]Score)
		}
		modelScores[key] = scoreFromLimitWindows(accountID, sessions, filterWindowsByModelKey(windows, key), claude, now)
	}
	base.ModelScores = modelScores
	base.FableSpent = claudeFableMeterSpent(windows, now)
	base.FableWeekHold = claudeFableWeekHold(windows, now)
	return base
}

// claudeFableMeterSpent is Score.FableSpent: the used fraction of the
// account's own Fable weekly meter. The Fable pool's window set also holds a
// copy of every account-wide window (the proxy and sr duplicate them into each
// feature, so the pool's headroom sees the general budget); a copy is not the
// meter and is skipped, so a spent general week never reads as spent Fable.
// No Fable window reads 0, and so does the unused placeholder (0% used): an
// unknown meter reads like an untouched one. So does a meter whose reported
// reset (ResetAt) has passed: that reading is from before the roll, and the
// meter has refilled since (liveWindow, upstream 4e80ede7), as the Fable pool's
// own score already reads it.
func claudeFableMeterSpent(windows []LimitWindow, now time.Time) float64 {
	spent := 0.0
	for _, window := range windows {
		if limitWindowModelKey(window) != claudeFablePoolKey || !isWeeklyWindow(window) || !liveWindow(window, now) ||
			copiesAccountWindow(window, windows) {
			continue
		}
		if used := clampPercent(window.UsedPercent) / 100; used > spent {
			spent = used
		}
	}
	return spent
}

// copiesAccountWindow reports whether window is an account-wide window
// duplicated into a feature: the same reading under the same name.
func copiesAccountWindow(window LimitWindow, windows []LimitWindow) bool {
	for _, base := range windows {
		if limitWindowModelKey(base) == "" && base.Name == window.Name && base.UsedPercent == window.UsedPercent &&
			base.LimitWindowSeconds == window.LimitWindowSeconds && base.ResetAfterSeconds == window.ResetAfterSeconds {
			return true
		}
	}
	return false
}

const claudeFablePoolKey = "claudefable"

// claudeFinalDay is the last day of a week, in which an owner's reserve is lifted
// (reserveReleased).
const claudeFinalDay = 24 * time.Hour

// claudeOtherPoolKey is the pool of every Claude model outside the families
// (the proxy's agentclaude.OtherFeature; Haiku today). Anthropic meters it on
// the account-wide windows but admits it where it refuses the families: with
// the week read as spent it answered Haiku "allowed_warning" and Opus and
// Sonnet 429 (PATCHES §130). So an account-wide exhaustion mark, which a
// family's rejection sets, does not hold it; a mark for the pool itself does.
const claudeOtherPoolKey = "claudeother"

var claudeFamilyPoolKeys = map[string]bool{
	claudeFablePoolKey: true,
	"claudeopus":       true,
	"claudesonnet":     true,
}

// claudeFamily reports whether windows are a Claude subscription's: it reports a
// weekly quota pool of one of its families. In practice that is the Fable window:
// Opus and Sonnet buckets come back null and publish no window (PATCHES §24), and
// the proxy always carries a Fable window, reported, probed, or its unused fallback.
func claudeFamily(windows []LimitWindow) bool {
	return slices.ContainsFunc(windows, func(window LimitWindow) bool {
		return claudeFamilyPoolKeys[limitWindowModelKey(window)] && isWeeklyWindow(window)
	})
}

// bindingWeekly finds the most constrained weekly (non-short) window: the one
// with the least remaining, preferring a window that reports a real reset
// time when remainders tie (synthetic 0%-used windows carry no reset). A spend
// cap is long but never binds (LimitWindow.SpendCap).
type weeklyBinding struct {
	remaining float64
	reset     int64
	// unstarted is Score.WeeklyUnstarted: the binding window's reading gives
	// its whole length as left (PATCHES §86).
	unstarted bool
	found     bool
}

func bindingWeekly(windows []LimitWindow, now time.Time) weeklyBinding {
	binding := weeklyBinding{}
	for _, window := range windows {
		if !isWeeklyWindow(window) || window.SpendCap || !liveWindow(window, now) {
			continue
		}
		remaining := 1 - clampPercent(window.UsedPercent)/100
		// >=, as the pool board's fuse reads it: a second of upstream clock
		// skew must not turn an untouched week into a running one.
		unstarted := window.ResetAfterSeconds >= window.LimitWindowSeconds
		switch {
		case !binding.found || remaining < binding.remaining:
			binding = weeklyBinding{remaining: remaining, reset: window.ResetAfterSeconds, unstarted: unstarted, found: true}
		case remaining == binding.remaining && betterWeeklyReset(window.ResetAfterSeconds, binding.reset):
			binding.reset, binding.unstarted = window.ResetAfterSeconds, unstarted
		}
	}
	return binding
}

func betterWeeklyReset(candidate, current int64) bool {
	if current <= 0 {
		return candidate > 0
	}
	return candidate > 0 && candidate < current
}

// isWeeklyWindow is the long-window rule (upstream #379): at least
// longWindowMinSeconds, the ">= 6 days" rule internal/accounts and sr status
// use (IsLongQuotaWindow). A mid-length cap between a session window and that
// (OpenRouter "daily", Kimi "1d") still lowers Headroom, so an exhausted daily
// cap blocks routing, but it is not a weekly budget. Claude's and Codex's long
// windows are 7 days and unaffected.
func isWeeklyWindow(window LimitWindow) bool {
	return window.LimitWindowSeconds >= longWindowMinSeconds
}

// liveWindow reports whether a window's reading still describes its current
// period: false once the absolute reset it reported (ResetAt) is at or before
// now. Usage snapshots can be served after their provider reset when the
// telemetry endpoint is throttled, and the window has since refilled
// (upstream 4e80ede7). A window with no ResetAt is live.
func liveWindow(window LimitWindow, now time.Time) bool {
	return window.ResetAt.IsZero() || window.ResetAt.After(now)
}

// ModelKey reduces a request model (or a window feature name) to a comparison
// key by lowercasing and dropping non-alphanumeric characters, so a request
// model "gpt-5.3-codex-spark" and the upstream quota name "GPT-5.3-Codex-Spark"
// resolve to the same key. Matching is strict equality on this key: a regular
// model key ("gpt53codex") is a prefix of the Spark key ("gpt53codexspark"), so
// any looser (substring) match would misroute regular traffic into the Spark pool.
func ModelKey(model string) string {
	return normalizeModelKey(model)
}

func limitWindowModelKey(window LimitWindow) string {
	return normalizeModelKey(window.Feature)
}

func normalizeModelKey(value string) string {
	var b strings.Builder
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + ('a' - 'A'))
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		}
	}
	return b.String()
}

func distinctModelKeys(windows []LimitWindow) []string {
	seen := make(map[string]bool)
	var keys []string
	for _, window := range windows {
		key := limitWindowModelKey(window)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		keys = append(keys, key)
	}
	return keys
}

func filterWindowsByModelKey(windows []LimitWindow, key string) []LimitWindow {
	filtered := make([]LimitWindow, 0, len(windows))
	for _, window := range windows {
		if limitWindowModelKey(window) == key {
			filtered = append(filtered, window)
		}
	}
	return filtered
}

func scoreFromLimitWindows(accountID string, sessions int, windows []LimitWindow, claude bool, now time.Time) Score {
	// The window set's shape (a short window, a spend cap) is recorded for every
	// window: WeeklyOnly is a fact about what the provider publishes. Only a
	// live window's reading counts (measure).
	hasShortWindow := slices.ContainsFunc(windows, isShortWindow)
	hasSpendCap := slices.ContainsFunc(windows, func(window LimitWindow) bool { return window.SpendCap })
	// With no short window, a non-Claude provider is metered on its week alone
	// (WeeklyOnly below), so the week stands in for the short window and the
	// new-session floor guards it. A Claude account with no 5h reading keeps
	// ShortHeadroom at 1: no reading is no 5h constraint, and the week read as
	// one would refuse the last 5% of a budget that expires at the roll. A
	// spent week still reads exhausted through Headroom, and an upstream 429
	// through its exhaustion mark.
	score := Score{AccountID: accountID, Sessions: sessions, windows: windows}
	score.measure(now)
	if !hasShortWindow && !claude {
		score.ShortHeadroom = score.Headroom
	}
	if binding := bindingWeekly(windows, now); binding.found && binding.reset > 0 {
		score.WeeklyHeadroom = binding.remaining
		score.WeeklyRemaining = binding.remaining
		score.WeeklyResetAt = now.Add(time.Duration(binding.reset) * time.Second)
		score.WeeklyUnstarted = binding.unstarted
		// A weekly meter with no short window beside it is the whole shape of
		// the account. Recorded here, where the window set is in hand, because
		// a Claude account with no 5h reading lacks a short window too and is
		// not weekly-only.
		score.WeeklyOnly = !hasShortWindow && !claude
	} else if hasSpendCap && !hasShortWindow {
		// A usage-based Codex seat: its spend cap is the whole shape of the
		// account, as a weekly meter is a subscription seat's, so it reads
		// WeeklyOnly (gated by exhaustion and the floor alone), with no weekly
		// fields (PATCHES.md §42).
		score.WeeklyOnly = true
	}
	return score
}

// measure sets the headroom that the score's windows leave at now, and keeps
// only the live ones: one that has rolled is empty (liveWindow).
func (s *Score) measure(now time.Time) {
	s.windows = slices.DeleteFunc(slices.Clone(s.windows), func(window LimitWindow) bool { return !liveWindow(window, now) })
	s.Headroom, s.ShortHeadroom, s.ShortResetAfterSeconds, s.ShortWindowSeconds = 1, 1, 0, 0
	s.ExhaustedResetAt, s.ExhaustedResetUnknown = time.Time{}, false
	for _, window := range s.windows {
		remaining := 1 - clampPercent(window.UsedPercent)/100
		if remaining <= 0 {
			if window.ResetAt.IsZero() {
				s.ExhaustedResetUnknown = true
			} else if window.ResetAt.After(s.ExhaustedResetAt) {
				s.ExhaustedResetAt = window.ResetAt
			}
		}
		s.Headroom = min(s.Headroom, remaining)
		if isShortWindow(window) && remaining <= s.ShortHeadroom {
			s.ShortHeadroom, s.ShortResetAfterSeconds, s.ShortWindowSeconds = remaining, window.ResetAfterSeconds, window.LimitWindowSeconds
		}
	}
}

// roll is the score as its windows leave it at now, and whether one of them has
// rolled. A reading stands until the next one, which can be a while.
func (s Score) roll(now time.Time) (Score, bool) {
	rolled := slices.ContainsFunc(s.windows, func(window LimitWindow) bool { return !liveWindow(window, now) })
	if rolled {
		s.measure(now)
		if s.WeeklyOnly {
			s.ShortHeadroom = s.Headroom
		}
	}
	models, modelRolled := rollScores(s.ModelScores, now)
	s.ModelScores = models
	return s, rolled || modelRolled
}

// rollScores is scores with each as it is at now, and whether one has changed.
func rollScores(scores map[string]Score, now time.Time) (map[string]Score, bool) {
	out, changed := scores, false
	for key, score := range scores {
		if next, rolled := score.roll(now); rolled {
			if !changed {
				out, changed = maps.Clone(scores), true
			}
			out[key] = next
		}
	}
	return out, changed
}

// Window length classes (upstream #379). A window up to shortWindowMaxSeconds
// is a session (5h) limit. A window of at least longWindowMinSeconds is a
// weekly (or longer) limit; this matches the ">= 6 days" long-window rule used
// by internal/accounts and sr status (IsLongQuotaWindow), kept as a local
// constant because selectacct scores its own LimitWindow type. Windows in
// between are mid-length caps (isWeeklyWindow).
const (
	shortWindowMaxSeconds = 6 * 60 * 60
	longWindowMinSeconds  = 6 * 24 * 60 * 60
)

func isShortWindow(window LimitWindow) bool {
	if window.LimitWindowSeconds > 0 {
		return window.LimitWindowSeconds <= shortWindowMaxSeconds
	}
	return false
}

func clampPercent(value float64) float64 {
	switch {
	case value < 0:
		return 0
	case value > 100:
		return 100
	default:
		return value
	}
}

// LiveDebitPerRequest is the assumed cost of one routed request as a fraction
// of an account's short window: a score is debited by it for every request that
// the proxy itself routed to the account since the last usage refresh, so of
// accounts that are as good the one just used comes last. Deliberately an
// over-estimate (the real mean is about 0.3%).
const LiveDebitPerRequest = 0.020

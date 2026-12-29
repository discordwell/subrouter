package proxy

import (
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
)

func claudeUsageWindows(usage *agentclaude.UsageResponse) []accounts.UsageWindow {
	if usage == nil {
		return nil
	}
	var windows []accounts.UsageWindow
	// LimitWindowSeconds lets the scheduler classify a window as "short"
	// (<= 6h) versus account-wide. Anthropic's usage endpoint reports
	// utilization and a reset time but not the window length, so we encode the
	// known fixed lengths here. Without this the 5h window is never recognized
	// as short, so ShortHeadroom/ShortResetAfterSeconds/ExpiryPressure stay
	// dead for every Claude account and the GTO routing calculation ignores the
	// 5h rate limit (the one that actually bites mid-session).
	add := func(name, feature string, windowSeconds int64, limit *agentclaude.RateLimit) {
		if limit == nil || limit.Utilization == nil {
			return
		}
		window := accounts.UsageWindow{
			Name:               name,
			UsedPercent:        *limit.Utilization,
			LimitWindowSeconds: windowSeconds,
			Feature:            feature,
		}
		if reset, err := time.Parse(time.RFC3339, limit.ResetsAt); err == nil {
			window.ResetAt = reset
			seconds := int64(time.Until(reset).Seconds())
			if seconds < 0 {
				seconds = 0
			}
			window.ResetAfterSeconds = seconds
		}
		windows = append(windows, window)
	}
	const (
		fiveHourSeconds = int64(5 * 60 * 60)
		sevenDaySeconds = int64(7 * 24 * 60 * 60)
	)
	add("5h", "", fiveHourSeconds, usage.FiveHour)
	add("7d", "", sevenDaySeconds, usage.SevenDay)
	// A family has a window only when Anthropic reports a limit for it. Opus and
	// Sonnet have none of their own -- they spend the general 5h/7d budget -- and
	// the usage endpoint reports their buckets as null; a 0%-used placeholder
	// would read as a meter that does not exist. ForModel routes a model pool an
	// account does not publish on the account-wide windows
	// (absentPoolInheritsAccountScore), so none is needed to keep the account in
	// Opus/Sonnet routing. That Fable's is missing is what has a Fable model asked
	// for it (fetchClaudeOAuthUsageLive).
	limits := usage.ModelLimits()
	for _, family := range models.Families() {
		add(family.Window, family.Name, sevenDaySeconds, limits[family.Name])
	}
	//
	// The "extra" window is paid-usage REPORTING only. It carries ExtraUsage,
	// which scoreFromUsageWindows skips, so it never becomes a routing window.
	if usage.ExtraUsage != nil {
		extra := agentclaude.ExtraUsageInfoFromUsage(usage)
		used := 0.0
		if extra.Utilization != nil {
			used = *extra.Utilization
		}
		windows = append(windows, accounts.UsageWindow{Name: "extra", UsedPercent: used, ExtraUsage: extra})
	}
	return windows
}

func extraUsageFromWindows(windows []accounts.UsageWindow) *accounts.ExtraUsageInfo {
	for i := range windows {
		if windows[i].ExtraUsage != nil {
			copy := *windows[i].ExtraUsage
			return &copy
		}
	}
	return nil
}

func extraUsageLeft(windows []accounts.UsageWindow) bool {
	extra := extraUsageFromWindows(windows)
	left, _ := extra.Remaining()
	return extra != nil && extra.IsEnabled && left > 0
}

// claudeOtherFullReading is the most of an account-wide window the other pool
// reads as used (PATCHES §130): a window read as spent leaves it 1%, enough to
// rank last and not be refused.
const claudeOtherFullReading = 99.0

func scoreFromUsageWindows(provider accounts.Provider, accountID string, windows []accounts.UsageWindow) selectacct.Score {
	return ScoreFromUsageWindowsAt(provider, accountID, windows, time.Now())
}

// ScoreFromUsageWindowsAt is the score the router ranks an account by at now,
// from one usage reading.
func ScoreFromUsageWindowsAt(provider accounts.Provider, accountID string, windows []accounts.UsageWindow, now time.Time) selectacct.Score {
	// A cached reading's seconds to reset count from when it was read, and the
	// score reads them against now: re-anchored first, a reading served from
	// the 2-minute cache rolls its week at the reading's own reset time
	// (PATCHES §92.1).
	windows = accounts.ResetsAsOf(windows, now)
	limitWindows := make([]selectacct.LimitWindow, 0, len(windows)*2)
	// A model-pool request (fable/opus/sonnet) consumes the account-wide 5h/7d
	// windows too, so every feature pool's score must also reflect the base
	// windows: duplicate each base window into every distinct feature present.
	// Without this a pool with quota left on an account whose 5h window is
	// cooked would still score high and route traffic into guaranteed 429s.
	var features []string
	if provider == accounts.ProviderClaude {
		seen := map[string]bool{}
		for _, window := range windows {
			if window.Feature != "" && !seen[window.Feature] {
				seen[window.Feature] = true
				features = append(features, window.Feature)
			}
		}
	}
	hasExtra := extraUsageLeft(windows)
	for _, window := range windows {
		if window.ExtraUsage != nil {
			continue
		}
		limitWindows = append(limitWindows, selectacct.LimitWindow{
			Name:               window.Name,
			UsedPercent:        window.UsedPercent,
			LimitWindowSeconds: window.LimitWindowSeconds,
			ResetAfterSeconds:  window.ResetAfterSeconds,
			ResetAt:            window.ResetAt,
			Feature:            window.Feature,
			SpendCap:           accounts.IsSpendWindow(window),
		})
		if window.Feature == "" {
			for _, feature := range features {
				limitWindows = append(limitWindows, selectacct.LimitWindow{
					Name:               window.Name,
					UsedPercent:        window.UsedPercent,
					LimitWindowSeconds: window.LimitWindowSeconds,
					ResetAfterSeconds:  window.ResetAfterSeconds,
					ResetAt:            window.ResetAt,
					Feature:            feature,
				})
			}
			if provider == accounts.ProviderClaude && !accounts.IsSpendWindow(window) {
				// The other pool (PATCHES §130) draws on the same windows, but a
				// reading of 100% does not refuse it: Anthropic admitted Haiku on
				// a week the usage endpoint read as 100% (its own header said
				// 0.99) while it answered Opus and Sonnet 429. So the other pool
				// reads a full window as all but spent: last in the ranking,
				// never refused for it. Anthropic's own rejection of an
				// other-pool turn still marks it (claudeOtherPoolMarks). With extra
				// usage it admits one past five hours too, and bills it: there a full
				// window is spent.
				full := claudeOtherFullReading
				if hasExtra && window.LimitWindowSeconds <= int64(codexFiveHourWindow/time.Second) && config.InForce().PaysExtraUsage() {
					full = 100
				}
				limitWindows = append(limitWindows, selectacct.LimitWindow{
					Name:               window.Name,
					UsedPercent:        min(window.UsedPercent, full),
					LimitWindowSeconds: window.LimitWindowSeconds,
					ResetAfterSeconds:  window.ResetAfterSeconds,
					ResetAt:            window.ResetAt,
					Feature:            models.SmallPool,
				})
			}
		}
	}
	score := selectacct.ScoreFromLimitWindowsAt(accountID, 0, limitWindows, now)
	score.Provider = provider
	if score.Extra = hasExtra; hasExtra {
		for pool, own := range score.ModelScores { // it pays for a model with a limit of its own too
			own.Extra = score.Extra
			score.ModelScores[pool] = own
		}
	}
	return score
}

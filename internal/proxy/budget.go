package proxy

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
)

// What internal/budget is told of each account (PATCHES §146.1): its row of
// usage-status, this daemon's own or a peer's.

// fiveHourShare is the share of its account's week a full five-hour window
// holds. Codex: 18 windows of a Plus account, 2026-12. Claude: one window of a
// Max 20x account, of which 33% was 7 to 8 points of the week, 2026-12-22. The
// other plans are taken to hold the same share of their own weeks. Google: a guess,
// between the two others. Nobody has measured it.
var fiveHourShare = map[accounts.Provider]float64{accounts.ProviderCodex: 0.159, accounts.ProviderClaude: 0.22, ProviderGoogle: 0.2}

// PlanSize is a plan's week in weeks of its provider's standard plan, Claude
// Max 20x or Codex Plus. Claude's plans are sized by their names, and Codex Pro
// was measured at 13 to 15.5. Any other plan counts as the standard one.
func PlanSize(provider accounts.Provider, plan string) float64 {
	switch {
	case provider == accounts.ProviderClaude && plan == "max 5x":
		return 0.25
	case provider == accounts.ProviderClaude && plan == "pro":
		return 0.05
	case provider == accounts.ProviderCodex && plan == "pro":
		return 15
	}
	return 1
}

// budgetAccount is a row as the model's account, for turns on a quota pool ("",
// the account's own, or a selectacct.ModelKey). Sessions and what the owner
// holds back are left for the scheduler, which counts them at each pick.
//
// It is nil when no current reading says what the account has, and the ranking
// then places the account as neither empty nor full (budget.Unread):
//   - missing: the row has no windows, or none for the week;
//   - stale: it was read more than usageStatusLastGoodTTL ago, or the week it
//     describes has rolled since;
//   - refused: the provider would not answer, and the last good reading has
//     gone stale.
func budgetAccount(row AccountUsageStatus, pool string, now time.Time) *budget.Account {
	if left, billed := billedByUse(row); billed {
		return &budget.Account{ID: row.ID, Billed: true, Meters: []budget.Meter{{Size: 1, Left: left}}}
	}
	if row.UsageFetchedAt.IsZero() || now.Sub(row.UsageFetchedAt) > usageStatusLastGoodTTL {
		// What a claim gave back stands until it is read (§171.2).
		row.Windows = slices.DeleteFunc(slices.Clone(row.Windows), func(window accounts.UsageWindow) bool { return !window.FromClaim })
	}
	if pool == selectacct.ModelKey(models.SmallPool) {
		// A chat often begins with a small Haiku turn, which would keep it where its
		// main model is spent (§65).
		row.scarce = nil
	}
	windows, ownPool := budgetWindows(row, pool)
	size := PlanSize(row.Provider, row.PlanType)
	var week *budget.Meter
	var others []budget.Meter
	for _, window := range windows {
		meter, long, ok := budgetMeter(row, window, size, now)
		switch {
		case !ok:
		case !long || meter.Model != "":
			others = append(others, meter)
		case week == nil || meter.Left < week.Left || meter.Left == week.Left && meter.Refills.Before(week.Refills):
			week = &meter
		}
	}
	if week == nil {
		return nil
	}
	out := &budget.Account{ID: row.ID, Meters: append([]budget.Meter{*week}, others...), Burn: row.SessionBurn, Hours: row.SessionHours, Cap: row.SessionCap}
	if row.Provider == accounts.ProviderCodex && strings.HasPrefix(row.PlanType, "pro") {
		// A Codex Pro has no five-hour window, and its week is that of many Plus accounts. It
		// begins as early as one of them does, so they are spent in step. The owner,
		// 2027-01-01, of a Pro 200 that stood unused beside Plus accounts for weeks: "it doesn't
		// seem to be weighting accounts by their capacity", and "we should *already* be routing
		// to that account".
		out.Takes = time.Duration(float64(5*time.Hour) / fiveHourShare[row.Provider])
	}
	if !ownPool {
		out.Resets = budgetResets(row, now)
		out.ResetNext = row.ResetNext && len(out.Resets) > 0
		out.First = row.First.on(now)
	}
	return out
}

// billedByUse reports a Codex seat with no plan, and the share of its spend cap
// that is left. One without a cap says so by its plan's name alone. How old the
// reading is does not matter: the seat costs money either way.
func billedByUse(row AccountUsageStatus) (left float64, billed bool) {
	left, billed = 1, len(row.Windows) == 0 && strings.HasSuffix(row.PlanType, "usage_based")
	for _, window := range row.Windows {
		if accounts.IsSpendWindow(window) {
			left, billed = min(left, 1-window.UsedPercent/100), true
		}
	}
	return max(left, 0), billed
}

// budgetWindows is the windows a turn on pool spends, and whether they are the
// pool's own. A Claude model spends the week beside any limit of its own. A
// Codex model with a quota of its own spends that and nothing else.
func budgetWindows(row AccountUsageStatus, pool string) (windows []accounts.UsageWindow, own bool) {
	var shared, ownWindows []accounts.UsageWindow
	for _, window := range row.Windows {
		switch {
		case window.ExtraUsage != nil || accounts.IsSpendWindow(window):
		case row.Provider == accounts.ProviderClaude || !accounts.IsModelScopedWindow(window):
			shared = append(shared, window)
		case selectacct.ModelKey(window.Feature) == pool:
			window.Feature = ""
			ownWindows = append(ownWindows, window)
		}
	}
	if len(ownWindows) > 0 {
		return ownWindows, true
	}
	return shared, false
}

// budgetMeter is a window as a meter, and whether it is a week or longer. A
// window is known by its length: Codex has reported its week as "primary" and
// as "secondary". It is false for one that says nothing the model can use.
func budgetMeter(row AccountUsageStatus, window accounts.UsageWindow, size float64, now time.Time) (meter budget.Meter, long, ok bool) {
	meter = budget.Meter{Size: size, Window: time.Duration(window.LimitWindowSeconds) * time.Second}
	long = accounts.IsLongQuotaWindow(window)
	family, _ := models.WithWindow(window.Name)
	switch {
	case !long && (window.LimitWindowSeconds <= 0 || fiveHourShare[row.Provider] == 0):
		return meter, long, false
	case !long:
		meter.Size *= fiveHourShare[row.Provider]
	case family.Name != "":
		meter.Model, meter.Size = selectacct.ModelKey(family.Name), size*cmp.Or(family.WeekShare, 1)
	default:
		meter.Model = selectacct.ModelKey(window.Feature)
	}
	if meter.Window <= 0 {
		meter.Window = 7 * 24 * time.Hour
	}
	meter.Left, meter.Scarce = meter.Size*min(max(1-window.UsedPercent/100, 0), 1), row.scarce[meter.Model]
	resets := window.ResetTime(row.UsageFetchedAt)
	started := window.LimitWindowSeconds <= 0 || window.ResetAfterSeconds < window.LimitWindowSeconds
	switch {
	case !started || resets.IsZero() && window.UsedPercent <= 0:
		return meter, long, true
	case resets.After(now):
		meter.Refills = resets
		return meter, long, true
	case !long && !resets.IsZero():
		// It has refilled since, and opens again at its next use.
		meter.Left = meter.Size
		return meter, long, true
	}
	return meter, long, false
}

// budgetResets is a row's saved resets, in the provider's order of use. One of
// an unknown kind, or whose expiry has not been read, is left out until it is.
func budgetResets(row AccountUsageStatus, now time.Time) []budget.Reset {
	list := row.Resets
	if info := row.ComplimentaryReset; list == nil && info != nil && info.WeekHeldUntil != "" {
		// A row restored at a start has the week reset's date and no list yet.
		spec, _ := accounts.ResetKindNamed(row.Provider, accounts.ResetKindClaudeWeek)
		list = []accounts.HeldReset{{Kind: spec.Kind, Count: 1, ExpiresAt: info.WeekHeldUntil, RestartsClock: spec.RestartsClock}}
	}
	var out []budget.Reset
	for _, held := range list {
		expires, dated := held.Expires()
		restarts, known := held.RestartsClock.Restarts()
		if !dated || !known || held.ManualOnly || !expires.After(now) {
			continue
		}
		reset := budget.Reset{Expires: expires, Restarts: restarts}
		if held.Kind == accounts.ResetKindClaudeFable {
			reset.Model = selectacct.ModelKey(models.Fable)
		}
		out = append(out, slices.Repeat([]budget.Reset{reset}, held.Count)...)
	}
	return out
}

// budgets is what each of this daemon's own accounts holds for turns on a quota
// pool, by ScoreKey. An account with no current reading is not in it.
func (s Server) budgets(poolModel string, now time.Time) map[string]*budget.Account {
	out := map[string]*budget.Account{}
	for _, row := range s.ownRows() {
		if account := budgetAccount(row, selectacct.ModelKey(poolModel), now); account != nil {
			out[selectacct.ScoreKey(schedulerAccountProvider(row.Provider), row.ID)] = account
		}
	}
	return out
}

// ownRows is the last reading of each of this daemon's OAuth accounts, with what
// the model needs beside it.
func (s Server) ownRows() []AccountUsageStatus {
	return s.withSessionFigures(s.withHeldResets(s.AccountRef.lastReadings()), time.Now())
}

// withSessionFigures is this daemon's rows, copied, with the most sessions each
// Claude account takes now (session_cap.go), what a running one spends
// there and how long it still goes on (session_burn.go), and whether the next reset is used once the week is
// spent, which is so only where the daemon claims by itself.
func (s Server) withSessionFigures(rows []AccountUsageStatus, now time.Time) []AccountUsageStatus {
	out, scarce := slices.Clone(rows), s.scarcity()
	for i := range out {
		out[i].scarce = scarce
	}
	if s.withFirsts(out, now); s.SchedulerRef == nil {
		return out
	}
	most, burn := s.admissionGate().mostSessions(now), s.sessionBurnOf(rows, now)
	on, _, _ := s.runningOn(now)
	hours := s.SchedulerRef.SessionHours()
	for i, row := range out {
		if row.Provider == accounts.ProviderClaude {
			out[i].SessionCap, out[i].SessionBurn = most(row.ID), burn(row)
			if n := on[row.ID]; n[0]+n[1] > 0 {
				out[i].SessionHours = (n[0]*hours[0] + n[1]*hours[1]) / (n[0] + n[1])
			}
		}
	}
	if mode := AutoReset(); (mode == AutoResetReal || mode == AutoResetCodex) && s.CredentialBroker == nil {
		next := s.resetsNext(s.withHeldResets(out), "", now)
		for i, row := range out {
			out[i].ResetNext = autoResetOf(accountProviderFor(row.Provider)) == AutoResetReal && next[selectacct.ScoreKey(schedulerAccountProvider(row.Provider), row.ID)]
		}
	}
	return out
}

// resetsNext is budget.Choose on this daemon's rows, by ScoreKey. A session has just
// met the limit of the account atLimit, so that has nothing left, whatever its last
// reading says. The agents are this machine's sessions, on whosever account.
func (s Server) resetsNext(rows []AccountUsageStatus, atLimit string, now time.Time) map[string]bool {
	out := map[string]bool{}
	for _, provider := range []accounts.Provider{accounts.ProviderClaude, accounts.ProviderCodex} {
		var pool []*budget.Account
		agents := s.SchedulerRef.Agents(provider)
		for _, row := range rows {
			account := budgetAccount(row, "", now)
			if account == nil || row.Provider != provider || s.pinOnlyAccount(row.ID) {
				continue
			}
			pool = append(pool, account)
			if row.ID == atLimit {
				account.Meters[0].Left, agents = 0, max(agents, 1)
			}
		}
		budget.Choose(pool, agents, now)
		for _, account := range pool {
			out[selectacct.ScoreKey(provider, account.ID)] = account.ResetNext
		}
	}
	return out
}

// lastReadings is the newest reading of each of this daemon's OAuth accounts:
// its row of the last usage sweep, with the windows of any read since. A claim
// drops the sweep's rows until somebody asks for usage, and the last good ones
// stand in for them (withHeldResets takes off them what the claim gave back).
func (r *AccountRef) lastReadings() []AccountUsageStatus {
	if r == nil {
		return nil
	}
	rows := map[string]AccountUsageStatus{}
	key := func(id string, provider accounts.Provider) string {
		return id + "\x00" + string(accountProviderFor(provider))
	}
	r.usageStatusMu.Lock()
	for _, good := range r.lastGoodUsage {
		rows[key(good.status.ID, good.status.Provider)] = good.status
	}
	for _, row := range r.usageStatusCache {
		rows[key(row.ID, row.Provider)] = row
	}
	r.usageStatusMu.Unlock()
	held, _ := r.Snapshot()
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	var out []AccountUsageStatus
	for _, account := range oauthAccounts(held) {
		provider := accountProviderFor(accountProviderOrCodex(account))
		row, ok := rows[key(account.ID, provider)]
		if !ok {
			row.ID, row.AuthMode = account.ID, account.AuthMode
		}
		row.Provider = provider
		entry, read := r.usageWindows[account.ID+"\x00"+string(accountProviderOrCodex(account))]
		if read && entry.at.After(row.UsageFetchedAt) && (entry.credentialKey == "" || entry.credentialKey == usageWindowsCredentialKey(account)) {
			row.Windows = mergeUsageWindows(row.Windows, entry.windows)
			row.UsageFetchedAt, row.UsageMeasuredAt = entry.at, entry.measuredAt()
		}
		out = append(out, row)
	}
	return out
}

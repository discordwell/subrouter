package proxy

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
)

func (s Server) handleAccountStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	forceRefresh := r.Method == http.MethodPost
	if s.AccountRef != nil {
		statuses := s.AccountRef.Statuses(r.Context(), forceRefresh)
		writeJSON(w, statuses)
		return
	}
	accounts := s.accountListContext(r.Context())
	out := make([]AccountStatus, 0, len(accounts))
	for _, account := range accounts {
		out = append(out, AccountStatus{
			ID:       account.ID,
			Provider: account.Provider,
			AuthMode: account.AuthMode,
			Label:    account.Label,
			Email:    account.Email,
			Source:   account.Source,
		})
	}
	writeJSON(w, out)
}

func (s Server) handleUsageStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.AccountRef != nil {
		snapshotOnly := parseBoolParam(r, "snapshot")
		// Whoever added an account with a command and looks here has to see it, so
		// a new generation of the accounts counts before the cached rows do.
		s.accountListSnapshotContext(r.Context())
		// The sweep and the scheduler refresh outlive a caller that hangs up:
		// both feed shared state (the 30 s cache, the router's scores), and a
		// short-capped reader must not be able to leave either half-filled.
		// See usageSweepTimeout.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), usageSweepTimeout)
		defer cancel()
		var statuses []AccountUsageStatus
		ok := true
		if snapshotOnly {
			var cached bool
			statuses, cached = s.AccountRef.UsageStatusSnapshot()
			if !cached {
				// Seed the controller once when no snapshot exists. Once seeded,
				// status reads remain read-only and use the last-known state.
				statuses, ok = s.AccountRef.UsageStatusesAvailable(ctx)
			}
		} else {
			read := s.AccountRef.UsageStatusesAvailable
			if r.URL.Query().Get("refresh") == "1" {
				read = s.AccountRef.UsageStatusesFreshAvailable
			}
			statuses, ok = s.readUsage(ctx, read)
		}
		if !ok {
			// No snapshot and the sweep did not land in time. An error, not
			// an empty list: readers take a non-200 as "unmeasured" and keep
			// their last reading, and an empty list as a measured-empty pool.
			http.Error(w, "usage sweep in progress", http.StatusServiceUnavailable)
			return
		}
		statuses = s.withResetWindows(s.AccountRef.withUsageBurn(s.usageRows(statuses)))
		if parseBoolParam(r, "detail") {
			statuses = s.withTokenomics(statuses)
		}
		writeLargeJSON(w, r, statuses)
		return
	}
	accounts := s.accountListContext(r.Context())
	out := make([]AccountUsageStatus, 0, len(accounts))
	for _, account := range accounts {
		out = append(out, AccountUsageStatus{
			AccountStatus: AccountStatus{
				ID:       account.ID,
				Provider: account.Provider,
				AuthMode: account.AuthMode,
				Label:    account.Label,
				Email:    account.Email,
				Source:   account.Source,
			},
		})
	}
	out = s.withKeyedProviderHealth(r.Context(), out)
	writeJSON(w, s.withCodexCapacityMarks(s.withClaudeCostTiers(withWeeklyCooked(s.withSessionActivity(s.withSessionCounts(s.withRequestTimeExhaustionWindows(out)))))))
}

// readUsage reads what the providers say of this machine's accounts, and has the choices go
// by it.
func (s Server) readUsage(ctx context.Context, read func(context.Context) ([]AccountUsageStatus, bool)) ([]AccountUsageStatus, bool) {
	// Captured before the sweep: a partial refresh that published while
	// this sweep ran must not be overwritten by its older view.
	scoreRevision := uint64(0)
	if s.SchedulerRef != nil {
		scoreRevision = s.SchedulerRef.ScoreRevision()
	}
	s.outdateReadings(time.Now())
	statuses, ok := read(ctx)
	if ok {
		// Scheduler first: normalization reads the scores this call refreshes.
		s.updateSchedulerFromUsageStatusesAtScoreRevision(ctx, statuses, scoreRevision)
	}
	return statuses, ok
}

// readBehind is readUsage for whoever does not wait until it is over, which is when the channel
// closes. ago is how old the last reading is, and only one older than that is repeated: else
// the channel is nil. All who ask meanwhile share one. The process waits for it before it ends,
// since it may renew a login.
func (s Server) readBehind(older time.Duration) (ago time.Duration, read <-chan struct{}) {
	ref := s.AccountRef
	ref.usageStatusMu.Lock()
	defer ref.usageStatusMu.Unlock()
	if ago = time.Since(ref.usageStatusAt); ref.usageBehind != nil {
		return ago, ref.usageBehind
	}
	if ago < older {
		return ago, nil
	}
	over, running := make(chan struct{}), ref.usageStatusSweep
	if !s.Lifecycle.StartBackground(func() {
		defer func() {
			if failed := recover(); failed != nil && s.Logger != nil {
				s.Logger.Error("reading the accounts of this machine panicked", "panic", fmt.Sprint(failed))
			}
			ref.usageStatusMu.Lock()
			ref.usageBehind = nil
			ref.usageStatusMu.Unlock()
			close(over)
		}()
		if running != nil {
			<-running.done
		}
		ctx, cancel := context.WithTimeout(context.Background(), usageSweepTimeout)
		defer cancel()
		s.readUsage(ctx, ref.UsageStatusesAvailable)
	}) {
		return ago, nil
	}
	ref.usageBehind = over
	return ago, over
}

// outdateReadings has an account read at the next look although its reading is under
// usageWindowsTTL old, once for each thing that the reading can't know: that a turn was
// refused since, or that a limit rolled. Where the answers to turns say what is used, they
// have said it.
func (s Server) outdateReadings(now time.Time) {
	r := s.AccountRef
	loaded, _ := r.Snapshot()
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	for _, account := range oauthAccounts(loaded) {
		key := account.ID + "\x00" + string(account.Provider)
		entry, asked := r.usageWindows[key], r.usageWindows[key].measuredAt()
		if asked.IsZero() || !entry.orderAt.IsZero() {
			continue
		}
		if s.SchedulerRef != nil && s.SchedulerRef.RefusedSince(schedulerAccountProvider(account.Provider), account.ID, asked) ||
			slices.ContainsFunc(entry.windows, func(w accounts.UsageWindow) bool {
				rolled := w.ResetTime(entry.at).Add(time.Second) // providers name the second
				return rolled.After(asked) && !rolled.After(now)
			}) {
			entry.at = now.Add(-usageWindowsTTL)
			r.usageWindows[key] = entry
		}
	}
}

// usageRows are this machine's accounts as its page shows them, and as the needs read them.
func (s Server) usageRows(rows []AccountUsageStatus) []AccountUsageStatus {
	return s.withAutoResets(s.withHeldResets(s.withNewSessionVerdicts(s.withNormalizedUsage(s.withCodexCapacityMarks(s.withClaudeCostTiers(withWeeklyCooked(s.withSessionActivity(s.withSessionCounts(s.withRequestTimeExhaustionWindows(s.withLogins(rows)))))))))))
}

func (s Server) withSessionCounts(statuses []AccountUsageStatus) []AccountUsageStatus {
	if s.Sessions == nil {
		return statuses
	}
	counts := SchedulerSessionCounts(s.Sessions)
	out := append([]AccountUsageStatus(nil), statuses...)
	for i := range out {
		out[i].AssignedSessions = counts[selectacct.ScoreKey(accountProviderFor(out[i].Provider), out[i].ID)]
		out[i].SessionsKnown = true
		if out[i].Provider == accounts.ProviderKimi ||
			(out[i].Provider == accounts.ProviderGrok && out[i].AuthMode == accounts.AuthModeOAuth) {
			out[i].Active = out[i].AssignedSessions > 0
		}
	}
	return out
}

const recentSessionActivityWindow = 24 * time.Hour

// withSessionActivity adds bounded, assignment-level metadata to the private
// usage view. It deliberately reports timestamps for retained sticky
// assignments rather than request bodies, user emails, or session IDs.
func (s Server) withSessionActivity(statuses []AccountUsageStatus) []AccountUsageStatus {
	if s.Sessions == nil {
		return statuses
	}
	now := time.Now().UTC()
	type aggregate struct {
		active int
		recent int
		first  time.Time
		last   time.Time
	}
	aggregates := map[string]aggregate{}
	for _, assignment := range s.Sessions.All() {
		provider := providerForStoredSession(assignment.AgentType)
		key := selectacct.ScoreKey(provider, assignment.AccountID)
		item := aggregates[key]
		if s.activeSession(assignment.AgentType, assignment.SessionID) {
			item.active++
		}
		if !assignment.UpdatedAt.IsZero() && now.Sub(assignment.UpdatedAt) <= recentSessionActivityWindow {
			item.recent++
		}
		if item.first.IsZero() || (!assignment.CreatedAt.IsZero() && assignment.CreatedAt.Before(item.first)) {
			item.first = assignment.CreatedAt
		}
		if assignment.UpdatedAt.After(item.last) {
			item.last = assignment.UpdatedAt
		}
		aggregates[key] = item
	}
	out := append([]AccountUsageStatus(nil), statuses...)
	for i := range out {
		item, ok := aggregates[selectacct.ScoreKey(accountProviderFor(out[i].Provider), out[i].ID)]
		if !ok {
			continue
		}
		out[i].ActiveSessions = item.active
		out[i].RecentSessions = item.recent
		if !item.first.IsZero() {
			first := item.first
			out[i].FirstSessionAt = &first
		}
		if !item.last.IsZero() {
			last := item.last
			out[i].LastSessionAt = &last
		}
	}
	return out
}

// withLogins has the rows say what was heard of their logins since they were read.
func (s Server) withLogins(rows []AccountUsageStatus) []AccountUsageStatus {
	out := slices.Clone(rows)
	for i := range out {
		if refusal, refused := s.logins().of(s.AccountRef.credentialSnapshot(out[i].Provider, out[i].ID)); refused {
			out[i].showRefusal(refusal)
		}
	}
	return out
}

func (s Server) withRequestTimeExhaustionWindows(statuses []AccountUsageStatus) []AccountUsageStatus {
	if s.SchedulerRef == nil {
		return statuses
	}
	now := time.Now()
	out := append([]AccountUsageStatus(nil), statuses...)
	for i := range out {
		status := &out[i]
		if status.AuthMode != accounts.AuthModeOAuth {
			continue
		}
		until, ok := s.SchedulerRef.ExhaustedUntilFor(status.Provider, status.ID, "")
		if !ok || !until.After(now) {
			continue
		}
		if _, refused := s.logins().of(s.AccountRef.credentialSnapshot(status.Provider, status.ID)); !refused && slices.ContainsFunc(status.Windows, func(window accounts.UsageWindow) bool {
			return window.Feature == "" && window.UsedPercent >= 100 && window.ResetTime(status.UsageFetchedAt).After(until)
		}) {
			continue // its own reading says that it is spent, and for longer
		}
		resetAfter := int64(until.Sub(now).Seconds())
		if resetAfter < 0 {
			resetAfter = 0
		}
		name := "request-limit"
		windowSeconds := int64(7 * 24 * 60 * 60)
		feature := ""
		if status.Provider == accounts.ProviderClaude {
			fable, _ := models.Of(models.Fable)
			name, feature = fable.Window, fable.Name
		}
		exhausted := accounts.UsageWindow{
			Name:               name,
			UsedPercent:        100,
			LimitWindowSeconds: windowSeconds,
			ResetAfterSeconds:  resetAfter,
			ResetAt:            until,
			Feature:            feature,
		}
		// Copy before writing: out copies only the rows, so Windows still
		// shares its array with the caller's -- the usage-status cache, the
		// last-good snapshots, the persisted file -- and replacing the
		// measured window in place wrote this synthetic 100% into them
		// (and raced concurrent readers of the same array).
		status.MeasuredWindows = append([]accounts.UsageWindow{}, status.Windows...)
		status.Windows = slices.Clone(status.MeasuredWindows)
		updated := false
		for j := range status.Windows {
			if status.Windows[j].Name == name {
				status.Windows[j] = exhausted
				updated = true
				break
			}
		}
		if !updated {
			status.Windows = append(status.Windows, exhausted)
		}
	}
	return out
}

package proxy

import (
	"errors"
	"os"
	"slices"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
)

// restoredUsageMaxAge bounds how old a saved observation may be and still
// seed routing. The previous worker rewrites the snapshot on every usage
// sweep, so a normal swap restores minutes-old windows; a long outage
// restores nothing and keeps the optimistic default.
const restoredUsageMaxAge = 2 * time.Hour

// SeedScoresFromRestoredUsage gives the scheduler the usage page that the last
// worker saved, and says of how many accounts. Until a new worker had read them
// itself, every account counted as full of room: on 2026-10-14 a session walked
// fourteen Claude accounts whose week was spent, one 429 each, 51 seconds after
// a start. What is seeded is not Fresh and does not mark the scheduler
// refreshed, so the first reading runs and replaces it.
func (s Server) SeedScoresFromRestoredUsage(now time.Time) int {
	if s.AccountRef == nil || s.SchedulerRef == nil {
		return 0
	}
	all, generation := s.AccountRef.Snapshot()
	scores := make([]selectacct.Score, 0, len(all))
	for _, account := range oauthAccounts(all) {
		windows, ok := s.AccountRef.restoredUsageWindows(account, now)
		if !ok {
			continue
		}
		score := scoreFromUsageWindows(account.Provider, account.ID, windows)
		score.Provider = account.Provider
		score.Fresh = false
		score.Credits = s.AccountRef.creditsLeft(account)
		scores = append(scores, score)
	}
	if len(scores) == 0 {
		return 0
	}
	if _, published := s.SchedulerRef.MergeScoresForAccountGeneration(scores, generation); !published {
		if s.Logger != nil {
			s.Logger.Warn("saved usage scores were not seeded; the account generation moved",
				"accounts", len(scores), "generation", generation)
		}
		return 0
	}
	return len(scores)
}

// restoredUsageWindows returns the saved windows for account as of now: a
// window whose reset has passed reads as unused (its quota is back; keeping
// the window keeps the account in that window's model pool), and the rest
// count down from now rather than from when they were observed.
func (r *AccountRef) restoredUsageWindows(account accounts.Account, now time.Time) ([]accounts.UsageWindow, bool) {
	key := account.ID + "\x00" + string(account.Provider)
	r.usageWindowsMu.Lock()
	entry, ok := r.usageWindows[key]
	r.usageWindowsMu.Unlock()
	// A Codex account that waits for its limit is not read again before that rolls, so
	// what OpenAI said of it counts until then, however long ago. Claude's has its page
	// read, since it would get a question of one token instead.
	waits := account.Provider == accounts.ProviderCodex && slices.ContainsFunc(entry.windows, func(w accounts.UsageWindow) bool {
		return w.Feature == "" && w.UsedPercent >= 100 && w.ResetAt.After(now)
	})
	if !ok || len(entry.windows) == 0 || entry.at.IsZero() || now.Sub(entry.at) > restoredUsageMaxAge && !waits {
		return nil, false
	}
	if entry.credentialKey != "" && entry.credentialKey != usageWindowsCredentialKey(account) {
		return nil, false
	}
	windows := make([]accounts.UsageWindow, 0, len(entry.windows))
	for _, window := range entry.windows {
		resetAt := window.ResetAt
		if resetAt.IsZero() && window.ResetAfterSeconds > 0 {
			resetAt = entry.at.Add(time.Duration(window.ResetAfterSeconds) * time.Second)
		}
		if !resetAt.IsZero() {
			if !resetAt.After(now) {
				window.UsedPercent = 0
				window.ResetAt = time.Time{}
				window.ResetAfterSeconds = 0
				windows = append(windows, window)
				continue
			}
			window.ResetAt = resetAt
			window.ResetAfterSeconds = int64(resetAt.Sub(now) / time.Second)
		}
		windows = append(windows, window)
	}
	return windows, len(windows) > 0
}

// askedAccount is when the providers were last asked about an account, and what they
// said. It lies in the file of the saved usage page and is written with it, so that a
// new worker asks only what the last one would have asked by now. It is good for the
// login that it names. Lost, it costs one more question about each account.
type askedAccount struct {
	ID       string            `json:"id"`
	Provider accounts.Provider `json:"provider"`
	Login    string            `json:"login"` // usageWindowsCredentialKey
	// Outdated is when a request for a saved reset went out or was answered. What was
	// asked before is left out, or the next worker would find the reset unused.
	Outdated time.Time `json:"outdated,omitzero"`
	// Page is when the page of its limits was asked for, whatever came of that.
	Page time.Time `json:"page,omitzero"`
	// Windows are the limits by the last answer, which usageWindowsEntry dates.
	Windows []accounts.UsageWindow `json:"windows,omitempty"`
	At      time.Time              `json:"at,omitzero"`
	OrderAt time.Time              `json:"order_at,omitzero"`
	Tried   time.Time              `json:"tried,omitzero"`
	Fresh   bool                   `json:"fresh,omitempty"`
	// Plan, Credits and Reset stood beside them (usageBeside), at BesideAt.
	Plan     string                           `json:"plan,omitempty"`
	Credits  *accounts.CreditsInfo            `json:"credits,omitempty"`
	Reset    *accounts.ComplimentaryResetInfo `json:"reset,omitempty"`
	BesideAt time.Time                        `json:"beside_at,omitzero"`
	// LoginAsked and LimitsAsked are when each question of one token went out.
	LoginAsked  time.Time `json:"login_asked,omitzero"`
	LimitsAsked time.Time `json:"limits_asked,omitzero"`
	// Doubted is when Anthropic refused a question that is not believed, and Doubt until
	// when (claudeDoubt).
	Doubted time.Time `json:"doubted,omitzero"`
	Doubt   time.Time `json:"doubt,omitzero"`
	// Resets are the saved resets that Claude's page named.
	Resets *askedResets `json:"resets,omitempty"`
	// Starts is how often in a row its week was started, and StartedAt when last.
	Starts    int       `json:"starts,omitempty"`
	StartedAt time.Time `json:"started_at,omitzero"`
	// Refused is the provider's refusal of this login that does not last, RefusedAt when
	// it was last heard, and Said its words. The others are on disk already (loginBook).
	Refused   *loginRefusal `json:"refused,omitempty"`
	RefusedAt time.Time     `json:"refused_at,omitzero"`
	Said      string        `json:"said,omitempty"`
}

type askedResets struct {
	Status  *agentclaude.ResetStatus `json:"status,omitempty"`
	Grants  []askedGrant             `json:"grants,omitempty"` // what the JSON of Status leaves out of each
	Windows []accounts.UsageWindow   `json:"windows,omitempty"`
	At      time.Time                `json:"at,omitzero"`
	Tried   time.Time                `json:"tried,omitzero"`
}

type askedGrant struct {
	Type       string `json:"type,omitempty"`
	Reason     string `json:"reason,omitempty"`
	SaysUsable bool   `json:"says_usable,omitempty"`
}

// askedAccounts is what this worker remembers of each account, and when a worker last
// read the Codex accounts by itself.
func (r *AccountRef) askedAccounts(all []accounts.Account) (asked []askedAccount, readAt time.Time, readOf string) {
	logins := oauthAccounts(all)
	asked = make([]askedAccount, len(logins))
	for i, account := range logins {
		a := &asked[i]
		a.ID, a.Provider, a.Login = account.ID, accountProviderOrCodex(account), usageWindowsCredentialKey(account)
		if sent := r.sharedSelfStarts().sent(selectacct.ScoreKey(schedulerAccountProvider(account.Provider), account.ID)); sent != nil {
			a.Starts, a.StartedAt = sent.Sends, sent.SentAt
		}
		if refusal, ok := r.logins().passing(account); ok {
			a.Refused, a.RefusedAt, a.Said = &refusal, refusal.at, refusal.cause.Error()
		}
	}
	r.usageWindowsMu.Lock() // before claudeResetMu, as a reading takes them (fetchUsageWindowsShared)
	defer r.usageWindowsMu.Unlock()
	r.claudeResetMu.Lock()
	defer r.claudeResetMu.Unlock()
	for i, account := range logins {
		a := &asked[i]
		a.Outdated = r.pagesOutdated[pageKey(account, "")]
		if read := r.pages[pageKey(account, limitsPage)]; read != nil && read.credential == a.Login && !read.began.Before(a.Outdated) {
			a.Page = read.began
		}
		if entry, ok := r.usageWindows[account.ID+"\x00"+string(account.Provider)]; ok && entry.credentialKey == a.Login && !entry.measuredAt().Before(a.Outdated) {
			a.Windows, a.At, a.OrderAt, a.Tried, a.Fresh = entry.windows, entry.at, entry.orderAt, entry.pageTried, entry.supplementalFresh
		}
		if said := r.usageBesides[account.ID+"\x00"+string(accountProviderOrCodex(account))]; !said.at.Before(a.Outdated) {
			a.Plan, a.Credits, a.Reset, a.BesideAt = said.plan, said.credits, said.reset, said.at
		}
		if doubt := r.claudeDoubts[account.ID+"\x00"+string(account.Provider)]; !doubt.asked.Before(a.Outdated) {
			a.Doubted, a.Doubt = doubt.asked, doubt.until
		}
		a.LoginAsked, a.LimitsAsked = r.questions[pageKey(account, loginQuestion)], r.questions[pageKey(account, limitsQuestion)]
		if known, ok := r.claudeResetStatuses[account.ID]; ok && account.Provider == accounts.ProviderClaude {
			a.Resets = &askedResets{Tried: known.triedAt}
			if known.status != nil && known.login == claudeResetLoginMark(account.Token) && !known.at.Before(a.Outdated) {
				a.Resets.Status, a.Resets.Windows, a.Resets.At = known.status, known.windows, known.at
				for _, grant := range known.status.Grants {
					a.Resets.Grants = append(a.Resets.Grants, askedGrant{grant.RawType, grant.RawUnavailableReason, grant.SaysUsable})
				}
			}
		}
	}
	return asked, r.readAt, r.readOf
}

func lastOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// restoreAsked has this worker go on from what another one asked later than it: the last
// one at its start, and the other one of an update for as long as both serve. A time
// that lies ahead was written by a clock that has been set back since, and counts for
// nothing. atStart also takes what later only this worker knows to have ended: a start
// of a week and a refused login.
func (r *AccountRef) restoreAsked(file durableUsageStatusSnapshot, now time.Time, atStart bool) {
	past := func(at time.Time) time.Time {
		if at.After(now) {
			return time.Time{}
		}
		return at
	}
	all, _ := r.Snapshot()
	held := map[string]accounts.Account{}
	for _, account := range oauthAccounts(all) {
		held[string(accountProviderOrCodex(account))+"\x00"+account.ID] = account
	}
	for _, a := range file.Asked {
		account, ok := held[string(a.Provider)+"\x00"+a.ID]
		if !atStart || !ok || a.Login != usageWindowsCredentialKey(account) {
			continue
		}
		if at := past(a.StartedAt); !at.IsZero() {
			starts := r.sharedSelfStarts()
			starts.mu.Lock()
			starts.runs[selectacct.ScoreKey(schedulerAccountProvider(account.Provider), account.ID)] = &selfStartRun{sends: a.Starts, lastSendAt: at}
			starts.mu.Unlock()
		}
		if at := past(a.RefusedAt); a.Refused != nil && !at.IsZero() {
			a.Refused.at, a.Refused.cause = at, errors.New(a.Said)
			r.logins().goOnFrom(account, *a.Refused)
		}
	}
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	r.claudeResetMu.Lock()
	defer r.claudeResetMu.Unlock()
	if at := past(file.ReadAt); at.After(r.readAt) {
		r.readAt, r.readOf = at, file.ReadOf
	}
	for _, a := range file.Asked {
		account, ok := held[string(a.Provider)+"\x00"+a.ID]
		if !ok || a.Login != usageWindowsCredentialKey(account) {
			continue
		}
		if r.questions == nil {
			r.questions = map[string]time.Time{}
		}
		outdated := lastOf(r.pagesOutdated[pageKey(account, "")], past(a.Outdated))
		if !outdated.IsZero() {
			if r.pagesOutdated == nil {
				r.pagesOutdated = map[string]time.Time{}
			}
			r.pagesOutdated[pageKey(account, "")] = outdated
		}
		for question, asked := range map[string]time.Time{loginQuestion: a.LoginAsked, limitsQuestion: a.LimitsAsked} {
			r.questions[pageKey(account, question)] = lastOf(r.questions[pageKey(account, question)], past(asked))
		}
		if read, page := r.pages[pageKey(account, limitsPage)], past(a.Page); !page.IsZero() && !page.Before(outdated) && (read == nil || !read.underWay() && page.After(read.began)) {
			if r.pages == nil {
				r.pages = map[string]*pageRead{}
			}
			over := make(chan struct{})
			close(over)
			r.pages[pageKey(account, limitsPage)] = &pageRead{began: page, over: over, credential: a.Login}
		}
		key := account.ID + "\x00" + string(account.Provider)
		if at := past(a.At); at.After(r.usageWindows[key].at) && !at.Before(outdated) {
			if r.usageWindows == nil {
				r.usageWindows = map[string]usageWindowsEntry{}
			}
			r.usageWindows[key] = usageWindowsEntry{windows: a.Windows, at: at, orderAt: past(a.OrderAt),
				pageTried: past(a.Tried), supplementalFresh: a.Fresh, credentialKey: a.Login}
		}
		// A page that came since has ended a doubt.
		if at := past(a.Doubted); at.After(r.claudeDoubts[key].asked) && at.After(r.usageWindows[key].at) && !at.Before(outdated) {
			if r.claudeDoubts == nil {
				r.claudeDoubts = map[string]claudeDoubt{}
			}
			r.claudeDoubts[key] = claudeDoubt{asked: at, until: a.Doubt}
		}
		beside := account.ID + "\x00" + string(accountProviderOrCodex(account))
		if at := past(a.BesideAt); at.After(r.usageBesides[beside].at) && !at.Before(outdated) {
			if r.usageBesides == nil {
				r.usageBesides = map[string]usageBeside{}
			}
			r.usageBesides[beside] = usageBeside{at: at, plan: a.Plan, credits: a.Credits, reset: a.Reset}
		}
		if a.Resets != nil {
			known := r.claudeResetStatuses[account.ID]
			// A claim has them asked for again at once.
			if at := past(a.Resets.Tried); !at.Before(outdated) {
				known.triedAt = lastOf(known.triedAt, at)
			}
			if status, at := a.Resets.Status, past(a.Resets.At); status != nil && len(a.Resets.Grants) == len(status.Grants) && at.After(known.at) && !at.Before(outdated) {
				for i, grant := range a.Resets.Grants {
					of := &status.Grants[i]
					of.RawType, of.RawUnavailableReason, of.SaysUsable = grant.Type, grant.Reason, grant.SaysUsable
				}
				known.status, known.windows, known.login, known.at = status, a.Resets.Windows, claudeResetLoginMark(account.Token), at
			}
			if r.claudeResetStatuses == nil {
				r.claudeResetStatuses = map[string]claudeResetStatusEntry{}
			}
			r.claudeResetStatuses[account.ID] = known
		}
	}
}

// askedByOthers takes over what another worker has written down since this one last read
// or wrote the file: what the one of an update's two asks, the other does not ask again.
func (r *AccountRef) askedByOthers() {
	if r == nil {
		return
	}
	r.usageStatusPersistMu.Lock()
	defer r.usageStatusPersistMu.Unlock()
	path := usageStatusSnapshotPath(r.store)
	written, err := os.Stat(path)
	if path == "" || err != nil || written.ModTime().Equal(r.usageStatusWritten) {
		return
	}
	r.usageStatusWritten = written.ModTime()
	if file, ok := readUsageStatusSnapshot(path); ok {
		r.restoreAsked(file, time.Now(), false)
	}
}

// SparedAtStart says which accounts a new worker leaves out of the reading at its
// start: Codex's if a worker read them lately (ReadWithin), and of Claude's whom the
// last one asked less than every ago and who waits for its limit, since that one would
// get a question of one token in place of a page. The next reading has them all.
func (s Server) SparedAtStart(every time.Duration, lately bool) func(accounts.Account) bool {
	now, known, spared := time.Now(), s.SchedulerRef.RefreshSeed(), map[string]bool{}
	all, _ := s.AccountRef.Snapshot()
	for _, account := range all {
		if account.Provider == accounts.ProviderClaude {
			_, waits := knownAccountWideQuotaReset(known.ScoreFor(account.Provider, account.ID), now)
			spared[account.ID] = waits || s.AccountRef.doubt(account).until.After(now) || now.Sub(s.AccountRef.limitsAsked(account)) < every
		}
	}
	return func(account accounts.Account) bool {
		return lately && accountProviderOrCodex(account) == accounts.ProviderCodex || account.Provider == accounts.ProviderClaude && spared[account.ID]
	}
}

// limitsAsked is when the limits of account were last asked for with its login of now.
func (r *AccountRef) limitsAsked(account accounts.Account) (at time.Time) {
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	login := usageWindowsCredentialKey(account)
	if page := r.pages[pageKey(account, limitsPage)]; page != nil && page.credential == login {
		at = page.began
	}
	if entry := r.usageWindows[account.ID+"\x00"+string(account.Provider)]; entry.credentialKey == login {
		at = lastOf(at, entry.pageTried) // a setup token has no page
	}
	return at
}

// NoteReading says that a worker has just read the Codex accounts by itself.
func (r *AccountRef) NoteReading() {
	all, _ := r.Snapshot()
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	r.readAt, r.readOf = time.Now(), usageStatusAccountKey(codexLogins(all))
}

// ReadWithin reports that a worker, this one or the last, read these Codex accounts by
// itself within that time. A look at the page or a chat's turn is no such reading.
func (r *AccountRef) ReadWithin(d time.Duration) bool {
	all, _ := r.Snapshot()
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	return !r.readAt.IsZero() && time.Since(r.readAt) < d && r.readOf == usageStatusAccountKey(codexLogins(all))
}

func codexLogins(all []accounts.Account) []accounts.Account {
	return slices.DeleteFunc(oauthAccounts(all), func(account accounts.Account) bool { return accountProviderOrCodex(account) != accounts.ProviderCodex })
}

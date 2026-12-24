package proxy

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/selectacct"
)

// The model beside the rules (PATCHES §146.2): at every placement the daemon
// ranks the same accounts both ways and logs where each would send the turn,
// and BudgetPath says what becomes of each account's budget.

const budgetPlacementMessage = "placement by budget and by the rules before it"

// logBudgetComparison ranks the accounts of a placement both ways, the peers
// with no current reading on budget alone, and logs where each would send the
// turn. It is called once the placement is made, outside the choice lock, so no
// other placement waits for it.
func (s Server) logBudgetComparison(scheduler selectacct.Scheduler, local []accounts.Account, peers, unread []crossPoolCandidate, placement *turnPlacement) {
	if s.Logger == nil {
		return
	}
	now := time.Now()
	routedBy, session := "rules", ""
	if scheduler.RanksOnBudget() {
		routedBy = "budget"
	}
	if placement != nil {
		session = placement.key
	}
	scheduler = scheduler.WithBudgets(s.budgets(scheduler.QuotaPool(), now))
	first := func(onBudget bool, peers []crossPoolCandidate) (label, why string) {
		ranking, candidates, byID := mergeAcrossPools(scheduler.RankOnBudget(onBudget), local, peers)
		picked, err := ranking.Pick(candidates)
		if err != nil {
			return "", ""
		}
		label = picked.ID
		if i, isPeer := byID[picked.ID]; isPeer {
			label = crossPoolCandidateLabel(peers[i])
		}
		return label, ranking.Offer(picked, now).Why(now)
	}
	byBudget, why := first(true, slices.Concat(peers, unread))
	byRules, _ := first(false, peers)
	s.Logger.Info(budgetPlacementMessage, "session", session, "by_budget", byBudget, "by_rules", byRules,
		"same", byBudget == byRules, "routed_by", routedBy, "why", why)
}

// BudgetPath is the route `sr status --why` reads.
const BudgetPath = "/_subrouter/budget.json"

// BudgetReport is every account of the pool, this daemon's own and its peers',
// by provider and then in the order the model spends them.
type BudgetReport struct {
	GeneratedAt time.Time `json:"generated_at"`
	// Routing is whether new sessions are placed in this order
	// (BudgetRouting).
	Routing bool `json:"routing"`
	// Judged: each account says whether it takes new chats. A daemon from before
	// that leaves it out.
	Judged   bool            `json:"judged"`
	Accounts []BudgetedEntry `json:"accounts"`
	// Paces is one for the accounts of a provider that the same agents reach.
	Paces []GroupPace `json:"paces,omitempty"`
	// UnreadPeers says, by name, why a peer's accounts are not listed.
	UnreadPeers map[string]string `json:"unread_peers,omitempty"`
}

// BudgetedEntry is one account of a BudgetReport.
type BudgetedEntry struct {
	Pool     string            `json:"pool"`
	Provider accounts.Provider `json:"provider"`
	ID       string            `json:"id"`
	Label    string            `json:"label,omitempty"`
	// Standing is "open", "unread", "crowded", "billed" or "spent".
	Standing string `json:"standing"`
	// Sessions run on the account now, of the Most it can pay for.
	Sessions int `json:"sessions"`
	Most     int `json:"most"`
	// Cap is the most it was found to take, zero when it was refused none.
	Cap int `json:"cap,omitempty"`
	// TakesChats is whether the router puts new chats on it, and Why says in a
	// sentence why, or why not.
	TakesChats bool   `json:"takes_chats"`
	Why        string `json:"why"`
	// Pace is how fast it is spent, and what is lost of it as its group is spent.
	Pace *AccountPace `json:"pace,omitempty"`
	// First is the wish of somebody who put it first.
	First *First `json:"first,omitempty"`

	offer  budget.Offer
	dues   []budget.Due
	spends map[string]float64
	rolls  time.Time
}

// AccountPace is in weeks of the provider's standard plan, as GroupPace is.
type AccountPace struct {
	Spends     float64   `json:"spends_per_hour"`
	Needs      float64   `json:"needs_per_hour"`
	NeedsUntil time.Time `json:"needs_until,omitzero"`
	Loses      float64   `json:"loses"`
}

// GroupPace is the pace of the accounts that the same agents reach. In one pool
// with the rest, an account that one machine alone reaches would hide that nobody
// spends it.
type GroupPace struct {
	Provider accounts.Provider `json:"provider"`
	Pools    []string          `json:"pools"`
	// HereOnly: only this machine's agents reach them.
	HereOnly bool     `json:"here_only"`
	Accounts []string `json:"accounts"`
	// Spends is by the rise of their meters over the last hour, six and 24.
	// Unmeasured accounts have no history of the six, and count as unspent.
	Spends     map[string]float64 `json:"spends_per_hour"`
	Unmeasured int                `json:"unmeasured,omitempty"`
	Needs      float64            `json:"needs_per_hour"`
	NeedsUntil time.Time          `json:"needs_until,omitzero"`
	// Loses is what is lost at the pace of the last six hours, Losses when.
	Loses  float64      `json:"loses"`
	Losses []budget.Due `json:"losses,omitempty"`
}

const paceWindow = "6h"

// paces is the pace of each group of entries, and gives each entry its own. An
// account that two machines have is counted once, where more agents reach it.
func paces(entries []BudgetedEntry, lends bool, now time.Time) (out []GroupPace) {
	type groupKey struct {
		provider accounts.Provider
		hereOnly bool
	}
	groups, dues, seen := map[groupKey]*GroupPace{}, map[groupKey][]budget.Due{}, map[string]bool{}
	of := func(entry *BudgetedEntry) groupKey {
		return groupKey{entry.Provider, entry.Pool == poolNameLocal && !lends}
	}
	order := make([]*BudgetedEntry, len(entries))
	for i := range entries {
		order[i] = &entries[i]
	}
	slices.SortStableFunc(order, func(a, b *BudgetedEntry) int {
		switch here := of(a).hereOnly; {
		case here == of(b).hereOnly:
			return 0
		case here:
			return 1
		}
		return -1
	})
	for _, entry := range order {
		key := of(entry)
		if len(entry.dues) == 0 || seen[string(entry.Provider)+entry.ID] {
			continue
		}
		seen[string(entry.Provider)+entry.ID] = true
		group := groups[key]
		if group == nil {
			group = &GroupPace{Provider: key.provider, HereOnly: key.hereOnly, Spends: map[string]float64{}}
			groups[key] = group
		}
		group.Accounts = append(group.Accounts, cmp.Or(entry.Label, entry.ID))
		if !slices.Contains(group.Pools, entry.Pool) {
			group.Pools = append(group.Pools, entry.Pool)
		}
		if _, measured := entry.spends[paceWindow]; !measured {
			group.Unmeasured++
		}
		for window, spends := range entry.spends {
			group.Spends[window] += spends
		}
		dues[key] = append(dues[key], entry.dues...)
	}
	lost := map[string]float64{}
	for key, group := range groups {
		pace := budget.PaceOf(group.Spends[paceWindow], dues[key], now)
		group.Needs, group.NeedsUntil, group.Losses = pace.Needs, pace.Until, pace.Losses
		for _, loss := range pace.Losses {
			group.Loses += loss.Weeks
			lost[string(key.provider)+loss.ID] += loss.Weeks
		}
		slices.Sort(group.Pools)
		out = append(out, *group)
	}
	for i := range entries {
		if entry := &entries[i]; len(entry.dues) > 0 {
			own := budget.PaceOf(0, entry.dues, now)
			entry.Pace = &AccountPace{entry.spends[paceWindow], own.Needs, own.Until, lost[string(entry.Provider)+entry.ID]}
		}
	}
	slices.SortFunc(out, func(a, b GroupPace) int {
		return cmp.Or(cmp.Compare(a.Provider, b.Provider), len(a.Accounts)-len(b.Accounts))
	})
	return out
}

// budgetedEntry is an account by the router's verdict on it and by what the model
// says of its budget. A box from before verdicts has none.
func budgetedEntry(pool string, row AccountUsageStatus, verdict *selectacct.NewSessionVerdict, sessions int, reserve float64, now time.Time) BudgetedEntry {
	out := BudgetedEntry{Pool: pool, Provider: row.Provider, ID: row.ID, Label: row.Label, Sessions: sessions, Cap: row.SessionCap,
		offer: budget.Offer{ID: row.ID, Standing: budget.Unread, Sessions: sessions}}
	out.Why = out.offer.Why(now)
	holds := budgetAccount(row, "", now)
	if holds != nil {
		holds.Sessions, holds.Kept = sessions, reserve*holds.Meters[0].Size
		out.offer, out.Most, out.Why = holds.Unclaimed("", now), holds.Most("", now), holds.Status(now)
		out.rolls = holds.Meters[0].Refills
		if verdict == nil || verdict.Reason != targetRefusedAuthInvalid {
			out.dues, out.spends = holds.Dues(), map[string]float64{}
			for window, figure := range row.Burn[usageMeterWeek] {
				if figure.Burn != nil && slices.Contains(usageBurnPoolWindows, window) {
					out.spends[window] = holds.Meters[0].Size * *figure.Burn / holds.Meters[0].Window.Hours()
				}
			}
		}
	}
	out.Standing = out.offer.Standing.String()
	out.TakesChats = out.offer.Standing != budget.Crowded && out.offer.Standing != budget.Spent
	switch {
	case verdict == nil:
	case verdict.Eligible:
		out.TakesChats = true
	case verdict.Reason == selectacct.VerdictAtCap && holds != nil:
		out.TakesChats, out.Why = false, holds.Full("", now)
	default:
		out.TakesChats, out.Most, out.Why = false, 0, refusedWords(verdict.Reason, row, holds, now)
	}
	if row.First.on(now) {
		if out.First = row.First; out.TakesChats {
			out.Why = "somebody put it first, and it " + strings.TrimPrefix(out.Why, "it ")
		} else {
			out.Why = "first, but takes none now: " + out.Why
		}
	}
	return out
}

// refusedWords is why the router's gate keeps new chats off an account.
func refusedWords(reason string, row AccountUsageStatus, holds *budget.Account, now time.Time) string {
	switch reason {
	case selectacct.VerdictHoldout:
		return "its owner keeps what is left"
	case selectacct.VerdictQueueClosed:
		return "it was sent too much at once, and rests"
	case targetRefusedAuthInvalid:
		return "its login is refused"
	case selectacct.VerdictExhausted, selectacct.VerdictShortFloor, selectacct.VerdictBurnProjection:
	default:
		return strings.ReplaceAll(reason, "_", " ")
	}
	if holds != nil && holds.Room("") == 0 && holds.Meters[0].Left == 0 {
		return holds.Status(now)
	}
	windows, _ := budgetWindows(row, "")
	for _, window := range windows {
		meter, long, ok := budgetMeter(row, window, 1, now)
		if !ok || long || meter.Refills.IsZero() || reason == selectacct.VerdictExhausted && meter.Left > 0 {
			continue
		}
		back := meter.Refills.Sub(now).Round(time.Minute)
		in := fmt.Sprintf("%dh%dm", int(back.Hours()), int(back.Minutes())%60)
		if meter.Left == 0 {
			return "its 5-hour window is out, back in " + in
		}
		return fmt.Sprintf("its 5-hour window has %.0f%% left, and is full again in %s", 100*meter.Left/meter.Size, in)
	}
	return "the provider refused it a turn"
}

// ownBudgets is this daemon's own accounts, without those for pinned chats.
func (s Server) ownBudgets(now time.Time) (out []BudgetedEntry) {
	scheduler := s.selectionScheduler("", "")
	for _, row := range s.AccountRef.withUsageBurn(s.withRequestTimeExhaustionWindows(s.ownRows())) {
		if s.pinOnlyAccount(row.ID) {
			continue
		}
		score, _ := scheduler.KnownScore(schedulerAccountProvider(row.Provider), row.ID)
		out = append(out, budgetedEntry(poolNameLocal, row,
			newSessionVerdictForRow(scheduler, schedulerAccountProvider(row.Provider), row, now), score.LiveSessions, score.Reserve, now))
	}
	return out
}

func (s Server) handleBudget(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	now := time.Now()
	report := BudgetReport{GeneratedAt: now.UTC(), Routing: BudgetRouting(), Judged: true, Accounts: []BudgetedEntry{}, UnreadPeers: map[string]string{}}
	report.Accounts = append(report.Accounts, s.ownBudgets(now)...)
	peers := s.peers()
	bodies := make([]AdminSnapshot, len(peers))
	deadline := now.Add(peerViewReadWait)
	var wg sync.WaitGroup
	for i, p := range peers {
		wg.Go(func() { bodies[i] = p.usageForDecision(deadline) })
	}
	wg.Wait()
	for i, p := range peers {
		entries, unread := peerBudgets(p.name(), bodies[i], now)
		report.Accounts = append(report.Accounts, entries...)
		if unread != "" {
			report.UnreadPeers[p.name()] = unread
		}
	}
	if callerIsHere(r) {
		for i := range report.Accounts {
			entry := &report.Accounts[i]
			entry.offer = entry.offer.SeenHere(entry.Pool == poolNameLocal)
		}
	}
	sortBudgeted(report.Accounts, now)
	report.Paces = paces(report.Accounts, s.Lends, now)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, report)
}

// sortBudgeted puts accounts by provider, and then in the router's order: the
// model's, with those that take no chat behind the rest.
func sortBudgeted(entries []BudgetedEntry, now time.Time) {
	slices.SortFunc(entries, func(a, b BudgetedEntry) int {
		return cmp.Or(cmp.Compare(a.Provider, b.Provider), takesLast(a)-takesLast(b), budget.Compare(a.offer, b.offer, now), cmp.Compare(a.ID, b.ID))
	})
}

func takesLast(entry BudgetedEntry) int {
	if entry.TakesChats {
		return 0
	}
	return 1
}

// peerBudgets is a peer's pooled accounts from its usage body, or why they
// cannot be read.
func peerBudgets(name string, usage AdminSnapshot, now time.Time) (entries []BudgetedEntry, unread string) {
	if len(usage.Body) == 0 {
		return nil, cmp.Or(peerViewError(usage.Err), "no usage reading from it yet")
	}
	var rows []remotePoolAccountUsage
	if err := json.Unmarshal(usage.Body, &rows); err != nil {
		return nil, "its usage body did not decode"
	}
	for _, row := range rows {
		sessions := 0
		if verdict := row.Normalized.NewSession; verdict != nil {
			sessions = verdict.LiveSessions
			if verdict.Reason == selectacct.VerdictPinOnly {
				continue
			}
		}
		if row.AuthMode == string(accounts.AuthModeOAuth) {
			entries = append(entries, budgetedEntry(name, row.budgetRow(usage.At), row.Normalized.NewSession, sessions, 0, now))
		}
	}
	return entries, ""
}

package proxy

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/selectacct"
)

// Where a chat was placed, for the log, and what becomes of each account's budget
// (BudgetPath, PATCHES §146.2).

const placementMessage = "chat placed"

// logPlacement says which account a ranking chose for a turn, and why.
func (s Server) logPlacement(turn *turnPlacement, placement crossPoolPlacement) {
	if s.Logger == nil || turn == nil {
		return // a side request is served where its chat is, or anywhere, and placed nowhere
	}
	account := placement.Account.ID
	if placement.Peer != nil {
		account = placement.Peer.String()
	}
	s.Logger.Info(placementMessage, "session", turn.key, "account", account, "why", placement.Why)
}

// With ?snapshot=1 the page goes by what this daemon has read already: it asks no box and no
// provider, and its unread_peers also names each box that does not answer now.
const BudgetPath = "/_subrouter/budget.json"

// BudgetReport is every account of the pool, this daemon's own and its peers',
// by provider and then in the order the model spends them.
type BudgetReport struct {
	GeneratedAt time.Time       `json:"generated_at"`
	Accounts    []BudgetedEntry `json:"accounts"`
	// Paces is one for the accounts of a provider that the same agents reach.
	Paces []GroupPace `json:"paces,omitempty"`
	// Scarce is how far each model with meters of its own runs short, 0 to 1.
	Scarce map[string]float64 `json:"scarce,omitempty"`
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
	// Sessions run on the account now, of the Most it takes.
	Sessions int `json:"sessions"`
	Most     int `json:"most"`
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
	out := BudgetedEntry{Pool: pool, Provider: row.Provider, ID: row.ID, Label: row.Label, Sessions: sessions,
		offer: budget.Offer{ID: row.ID, Standing: budget.Unread, Sessions: sessions}}
	out.Why = out.offer.Why(now)
	holds := budgetAccount(row, "", now)
	if holds != nil {
		holds.Sessions, holds.Kept = sessions, reserve*holds.Meters[0].Size
		out.offer, out.Most, out.Why = holds.Unclaimed("", now), holds.Most("", now), holds.Status(row.claims(), now)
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
	out.offer.Last = row.Last && !row.First.on(now)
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
	if out.offer.Last && out.TakesChats {
		out.Why = "set to go last, once no other account has room: " + out.Why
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
		return holds.Status(row.claims(), now)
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
	for _, row := range s.withAutoResets(s.AccountRef.withUsageBurn(s.withRequestTimeExhaustionWindows(s.ownRows()))) {
		if s.pinOnlyAccount(row.ID) {
			continue
		}
		score, _ := scheduler.KnownScore(schedulerAccountProvider(row.Provider), row.ID)
		row.Last = score.Last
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
	report := BudgetReport{GeneratedAt: now.UTC(), Scarce: s.scarcity()}
	if snapshot := parseBoolParam(r, "snapshot"); snapshot {
		report.Accounts, report.UnreadPeers = s.budgetsOf(now, (*RemotePool).cachedUsage, callerIsHere(r))
		for _, box := range s.knownBoxes() {
			if box.State != relay.Answers {
				report.UnreadPeers[box.Name] = cmp.Or(box.Words, "it does not answer")
			}
		}
	} else {
		report.Accounts, report.UnreadPeers = s.poolBudgets(now, now.Add(peerViewReadWait), callerIsHere(r))
	}
	report.Paces = paces(report.Accounts, s.Lends, now)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, report)
}

// poolBudgets is every account that a new chat can go to from here, as it was read last, in the
// router's order for an agent here or elsewhere, and why a box has none. A box's older
// figures are read anew, and waited for until then.
func (s Server) poolBudgets(now, until time.Time, here bool) (entries []BudgetedEntry, unread map[string]string) {
	return s.budgetsOf(now, func(p *RemotePool) AdminSnapshot { return p.usageForDecision(until) }, here)
}

// budgetsOf is poolBudgets by the pages of the boxes that read gives.
func (s Server) budgetsOf(now time.Time, read func(*RemotePool) AdminSnapshot, here bool) (entries []BudgetedEntry, unread map[string]string) {
	entries, unread = append([]BudgetedEntry{}, s.ownBudgets(now)...), map[string]string{}
	peers := s.peers()
	bodies := make([]AdminSnapshot, len(peers))
	var wg sync.WaitGroup
	for i, p := range peers {
		wg.Go(func() { bodies[i] = read(p) })
	}
	wg.Wait()
	for i, p := range peers {
		its, why := peerBudgets(p.name(), bodies[i], s.scarcity(), now)
		if entries = append(entries, its...); why != "" {
			unread[p.name()] = why
		}
	}
	if here {
		for i := range entries {
			entries[i].offer = entries[i].offer.SeenHere()
		}
	}
	sortBudgeted(entries, now)
	return entries, unread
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

// peerBudgets is a peer's pooled accounts from its page, or why there is none.
func peerBudgets(name string, usage AdminSnapshot, scarce map[string]float64, now time.Time) (entries []BudgetedEntry, unread string) {
	if usage.At.IsZero() {
		return nil, cmp.Or(usage.Err, "no usage reading from it yet")
	}
	for _, row := range usage.Rows {
		sessions, verdict := 0, row.newSession()
		if verdict != nil {
			sessions = verdict.LiveSessions
			if verdict.Reason == selectacct.VerdictPinOnly {
				continue
			}
		}
		if row.AuthMode == accounts.AuthModeOAuth {
			row = usage.budgetRow(row)
			row.scarce = scarce
			entries = append(entries, budgetedEntry(name, row, verdict, sessions, row.Keeps, now))
		}
	}
	return entries, ""
}

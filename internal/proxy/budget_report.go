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

	offer budget.Offer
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

func (s Server) handleBudget(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	now := time.Now()
	report := BudgetReport{GeneratedAt: now.UTC(), Routing: BudgetRouting(), Judged: true, Accounts: []BudgetedEntry{}, UnreadPeers: map[string]string{}}
	scheduler := s.selectionScheduler("", "")
	for _, row := range s.withRequestTimeExhaustionWindows(s.ownRows()) {
		if s.pinOnlyAccount(row.ID) {
			continue
		}
		score, _ := scheduler.KnownScore(schedulerAccountProvider(row.Provider), row.ID)
		report.Accounts = append(report.Accounts, budgetedEntry(poolNameLocal, row,
			newSessionVerdictForRow(scheduler, schedulerAccountProvider(row.Provider), row, now), score.LiveSessions, score.Reserve, now))
	}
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

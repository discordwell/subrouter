package proxy

import (
	"cmp"
	"encoding/json"
	"net/http"
	"slices"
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

// BudgetPath is the route `srq pool --why` reads.
const BudgetPath = "/_subrouter/budget.json"

// BudgetReport is every account of the pool, this daemon's own and its peers',
// by provider and then in the order the model spends them.
type BudgetReport struct {
	GeneratedAt time.Time `json:"generated_at"`
	// Routing is whether new sessions are placed in this order
	// (BudgetRouting).
	Routing  bool            `json:"routing"`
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
	// Why says in a sentence what becomes of its budget.
	Why string `json:"why"`

	offer budget.Offer
}

func budgetedEntry(pool string, row AccountUsageStatus, sessions int, reserve float64, now time.Time) BudgetedEntry {
	out := BudgetedEntry{Pool: pool, Provider: row.Provider, ID: row.ID, Label: row.Label, Sessions: sessions, Cap: row.SessionCap,
		offer: budget.Offer{ID: row.ID, Standing: budget.Unread, Sessions: sessions}}
	out.Why = out.offer.Why(now)
	if holds := budgetAccount(row, "", now); holds != nil {
		holds.Sessions, holds.Kept = sessions, reserve*holds.Meters[0].Size
		out.offer, out.Most, out.Why = holds.Unclaimed("", now), holds.Most("", now), holds.Status(now)
	}
	out.Standing = out.offer.Standing.String()
	return out
}

func (s Server) handleBudget(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	now := time.Now()
	report := BudgetReport{GeneratedAt: now.UTC(), Routing: BudgetRouting(), Accounts: []BudgetedEntry{}, UnreadPeers: map[string]string{}}
	scheduler := s.selectionScheduler("", "")
	for _, row := range s.withRequestTimeExhaustionWindows(s.ownRows()) {
		if s.pinOnlyAccount(row.ID) {
			continue
		}
		score, _ := scheduler.KnownScore(schedulerAccountProvider(row.Provider), row.ID)
		report.Accounts = append(report.Accounts, budgetedEntry(poolNameLocal, row, score.LiveSessions, score.Reserve, now))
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

// sortBudgeted puts accounts by provider, and then in the model's order.
func sortBudgeted(entries []BudgetedEntry, now time.Time) {
	slices.SortFunc(entries, func(a, b BudgetedEntry) int {
		return cmp.Or(cmp.Compare(a.Provider, b.Provider), budget.Compare(a.offer, b.offer, now), cmp.Compare(a.ID, b.ID))
	})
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
			entries = append(entries, budgetedEntry(name, row.budgetRow(usage.At), sessions, 0, now))
		}
	}
	return entries, ""
}

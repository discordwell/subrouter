package proxy

import (
	"time"

	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/selectacct"
)

// How far a model with a limit of its own runs short (budget.Scarcity), which is
// Fable today. It is measured, and no setting and no name of a Fable model turns it on.

// scarcityWindows are the hours that the spending is taken from, the highest of
// them: the last hour sees a model that has just come out, and the longer ones keep
// what it needs through a pause.
var scarcityWindows = []string{"1h", "6h"}

// MeteredAccount is what an account holds, and how its meters rose.
type MeteredAccount struct {
	Holds *budget.Account
	Burn  UsageBurn
}

// scarcitySeries is the series of the usage history that each such meter has, by the
// model that budgetMeter gives it. A meter without one is never found short.
var scarcitySeries = map[string]string{selectacct.ModelKey(agentclaude.FableFeature): usageMeterFable}

// Scarcity is budget.Scarcity of each such model on the accounts of a pool.
func Scarcity(pool []MeteredAccount, now time.Time) map[string]float64 {
	out := map[string]float64{}
	for model, series := range scarcitySeries {
		var dues []budget.Due
		spends := map[string]float64{}
		for _, a := range pool {
			if a.Holds == nil {
				continue
			}
			for _, m := range a.Holds.Meters {
				if m.Model != model {
					continue
				}
				dues = append(dues, a.Holds.ModelDues(m, now)...)
				for _, window := range scarcityWindows {
					if figure := a.Burn[series][window]; figure.Burn != nil {
						spends[window] += m.Size * *figure.Burn / m.Window.Hours()
					}
				}
			}
		}
		most := 0.0
		for _, spent := range spends {
			most = max(most, spent)
		}
		if short := budget.Scarcity(most, dues, now); short > 0 {
			out[model] = short
		}
	}
	return out
}

// noteScarcity measures it for the choices of the next half minute, on the accounts
// that chats can reach from here: this daemon's own, and its peers' as their last
// pages had them.
func (s Server) noteScarcity(now time.Time) {
	var pool []MeteredAccount
	seen := map[string]bool{}
	add := func(row AccountUsageStatus) {
		if key := selectacct.ScoreKey(row.Provider, row.ID); !seen[key] && !s.pinOnlyAccount(row.ID) {
			seen[key] = true
			pool = append(pool, MeteredAccount{Holds: budgetAccount(row, "", now), Burn: row.Burn})
		}
	}
	for _, row := range s.AccountRef.withUsageBurn(s.AccountRef.lastReadings()) {
		add(row)
	}
	for _, peer := range s.peers() {
		page := peer.cachedUsage()
		if time.Since(page.At) > resetPeerRefreshAge {
			peer.usageForDecision(time.Time{}) // for the next time, and for whoever asks for the names (PeerAccountNamesPath)
		}
		rows, err := peer.decoded.rows(page.Body)
		if err != nil || now.Sub(page.At) > usageBurnPeerMaxAge {
			continue
		}
		for _, row := range rows {
			if verdict := row.Normalized.NewSession; verdict == nil || verdict.Reason != selectacct.VerdictPinOnly {
				add(row.budgetRow(page.At, nil))
			}
		}
	}
	scarce := Scarcity(pool, now)
	s.AccountRef.scarce.Store(&scarce)
}

// scarcity is what was measured last, nothing before the first time.
func (s Server) scarcity() map[string]float64 {
	if s.AccountRef == nil {
		return nil
	}
	if scarce := s.AccountRef.scarce.Load(); scarce != nil {
		return *scarce
	}
	return nil
}

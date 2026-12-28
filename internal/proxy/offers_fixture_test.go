package proxy

import (
	"encoding/json"
	"math"
	"net/http"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// asOlder is a box whose build knows no question for offers.
func asOlder(p *RemotePool) *RemotePool {
	p.noOffersUntil.Store(math.MaxInt64)
	return p
}

// answeredOffers has a made-up box answer the question of another one for its offers, by what
// its usage page says of its accounts, and reports whether r was that question.
func answeredOffers(w http.ResponseWriter, r *http.Request, page func() []byte) bool {
	if r.URL.Path != offerPath {
		return false
	}
	var question offerQuestion
	var rows []remotePoolAccountUsage
	_ = json.NewDecoder(r.Body).Decode(&question)
	_ = json.Unmarshal(page(), &rows)
	turn, err := question.request(r.Context(), r.RemoteAddr)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return true
	}
	provider, model := providerForRequest(agentOfTurn(turn), turn.URL.Path), session.ExtractModel(turn, 1<<20)
	if provider == accounts.ProviderClaude {
		model = claudePoolModel(model)
	}
	key, now := selectacct.ModelKey(model), time.Now()
	answer := offerAnswer{Offers: []accountOffer{}}
	for _, row := range rows {
		normalized := row.Normalized
		if pool, ok := normalized.Pools[key]; ok && key != "" {
			normalized = inheritPeerAccountFacts(pool, normalized)
		}
		verdict := normalized.NewSession
		if row.Provider != string(provider) || verdict == nil {
			continue
		}
		offer := accountOffer{Offer: budget.Offer{ID: row.ID, Standing: budget.Unread, Sessions: verdict.LiveSessions}}
		if held := budgetAccount(row.budgetRow(now, nil), key, now); held != nil {
			held.Sessions = verdict.LiveSessions
			offer.Offer = held.Unclaimed(key, now)
		}
		if rolls := normalized.SecondsToWeeklyRoll; rolls != nil {
			offer.Loss.At = now.Add(time.Duration(*rolls * float64(time.Second)))
			offer.Loss.StartBy = offer.Loss.At
		}
		switch {
		case verdict.Eligible:
		case verdict.Reason == selectacct.VerdictAtCap:
			offer.Standing = budget.Crowded
		default:
			offer.Refused = verdict.Reason
		}
		answer.Offers = append(answer.Offers, offer)
	}
	writeJSON(w, answer)
	return true
}

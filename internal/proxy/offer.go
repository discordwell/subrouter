package proxy

import (
	"encoding/json"
	"net/http"
	"slices"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// A daemon that places a chat asks the other boxes, at that moment, what they would give
// it. Each answers for its own accounts, by the same choice that places a chat there
// (accountForSessionProviderWithOptions). So nobody ranks a copy of somebody else's
// accounts, and the box has the last word when it is told to take the chat (handlePlace).

const offerPath = "/_subrouter/offer"

// offerQuestion is a turn without its body, and the names that its chat may be known by.
type offerQuestion struct {
	placement
	Sessions []string `json:"sessions,omitempty"`
}

// offerAnswer says first whether the chat lives on this box already, which is all there is
// to say then. The offers are the box's accounts that could take the turn, now or another
// time, the best place first.
type offerAnswer struct {
	whoseAnswer
	Offers []accountOffer `json:"offers"`
}

// accountOffer is one account as a place for one more chat, now.
type accountOffer struct {
	budget.Offer
	// Refused is why the account takes no new chat whatever it has left, "" when it does:
	// a selectacct.Verdict reason, or that its login is dead. An account that only has its
	// number of chats is Crowded and refuses nothing.
	Refused string `json:"refused,omitempty"`
	// Sheds is how often in a row the provider had no capacity for the model there.
	Sheds int `json:"sheds,omitempty"`
}

// handleOffer answers another box. It changes nothing here.
func (s Server) handleOffer(w http.ResponseWriter, r *http.Request) {
	if !s.handoverAllowed(r) {
		http.NotFound(w, r)
		return
	}
	var question offerQuestion
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, handoverMaxBytes)).Decode(&question) != nil {
		http.Error(w, "invalid question", http.StatusBadRequest)
		return
	}
	turn, err := question.request(r.Context(), r.RemoteAddr)
	if err != nil {
		http.Error(w, "invalid question", http.StatusBadRequest)
		return
	}
	agent := session.ExtractAgentType(turn)
	provider := providerForRequest(agent, turn.URL.Path)
	agent = agentTypeForProviderSession(agent, provider)
	sessionID := session.ExtractID(turn, s.MaxBodyBytes)
	answer := offerAnswer{whoseAnswer: s.whose(agent, question.Sessions)}
	if answer.Session == "" && s.Lifecycle.Draining() {
		// The process that took over counts the chats that have come since.
		w.Header().Set(subrouterReasonHeader, relay.ReasonDraining)
		http.Error(w, "subrouter is draining", http.StatusServiceUnavailable)
		return
	}
	if answer.Session == "" && !sideChannelRequest(provider, agent, sessionID, turn) {
		_, _, _, _, err = s.accountForSessionProviderWithOptions(provider, agent, sessionID, turn, accountSelectionOptions{ignoreForcedAccount: true, offers: &answer.Offers})
		if err != nil {
			s.writeAccountSelectionUnavailable(w, turn, err)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}

// whose is the first of the sessions that is warm here.
func (s Server) whose(agent string, sessions []string) whoseAnswer {
	for _, id := range sessions {
		// A daemon that drains takes back only what it is running.
		if account, idle, _ := s.warmHere(agent, id); account != "" {
			if known, ok := s.Sessions.Get(agent, id); ok && idle > 0 && !known.AnsweredAt.IsZero() {
				idle = max(idle, time.Since(known.AnsweredAt))
			}
			return whoseAnswer{Session: id, Account: account, Idle: idle}
		}
	}
	return whoseAnswer{}
}

// offers is these accounts of this daemon as places for a turn of the session, the best
// first. The chats that run count as they stand, and the session itself does not.
func (s Server) offers(scheduler selectacct.Scheduler, candidates []accounts.Account, agent, sessionID string) (out []accountOffer) {
	candidates = oauthAccounts(candidates)
	if len(candidates) == 0 {
		return nil
	}
	if s.ActiveSessions != nil && s.Sessions != nil {
		scheduler = scheduler.WithLiveSessionCounts(liveSessionCounts(s.Sessions, s.ActiveSessions, session.ScopedSessionKey(agent, sessionID)))
	}
	now := time.Now()
	ranked, err := scheduler.WithEqualPools().Explain(SchedulerAccounts(candidates))
	if err != nil {
		return nil
	}
	for _, place := range ranked {
		id, provider := place.Account.ID, place.Account.Provider
		offer := accountOffer{Offer: scheduler.WithEqualPools().Offer(place.Account, now), Sheds: scheduler.CapacityFailures(provider, id)}
		if verdict := scheduler.NewSessionVerdict(provider, id, now); !verdict.Eligible && verdict.Reason != selectacct.VerdictAtCap {
			offer.Refused = verdict.Reason
		}
		if i := slices.IndexFunc(candidates, func(a accounts.Account) bool { return a.ID == id }); i >= 0 {
			if _, dead := s.refusedLogin(candidates[i]); dead {
				offer.Refused = targetRefusedAuthInvalid
			}
		}
		out = append(out, offer)
	}
	return out
}

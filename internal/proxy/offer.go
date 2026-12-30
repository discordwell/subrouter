package proxy

import (
	"cmp"
	"encoding/json"
	"net/http"
	"slices"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// A daemon that places a chat asks the other boxes, at that moment, what they would give
// it. Each answers for its own accounts, by the same choice that places a chat there
// (accountForSessionProviderWithOptions). So nobody ranks a copy of somebody else's
// accounts, and the box has the last word when it is told to take the chat (handlePlace).

const offerPath = "/_subrouter/offer"

// readFirst is how long an offer waits for a reading, well under what others wait for it
// (lateBox).
const readFirst = time.Second

// offerQuestion is a turn without its body, and the names that its chat may be known by.
type offerQuestion struct {
	placement
	Sessions []string `json:"sessions,omitempty"`
	// Served names the chat when it has changed its main model. Then only a box that has
	// served it on the model that it asks for now has anything of it.
	Served string `json:"served,omitempty"`
}

// offerAnswer says first whether the chat lives on this box already, which is all there is
// to say then. The offers are the box's accounts that could take the turn, now or another
// time, the best place first.
type offerAnswer struct {
	whoseAnswer
	Offers []accountOffer `json:"offers"`
	// Counted is the chats that count in them (inFlight.names). A build from before 2026-12-30 names
	// only those whose first turn has not come, and one from before 2026-12-28 none.
	Counted []string `json:"arrivals,omitempty"`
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

	// away: the chat's agent sits on the machine that chooses, and the account is another
	// one's (seenFrom).
	away bool
	// cached: past the plans one place is as good as another, but for the one where the chat's cache is.
	cached bool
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
	answer := offerAnswer{whoseAnswer: s.whose(agentOfTurn(turn), question.Sessions)}
	if question.Served != "" {
		answer.whoseAnswer = s.servedOn(agentOfTurn(turn), question.Served, session.ExtractModel(turn, s.MaxBodyBytes))
	}
	if answer.Session == "" {
		if s.Lifecycle.Draining() {
			// The process that took over counts the chats that have come since.
			w.Header().Set(subrouterReasonHeader, relay.ReasonDraining)
			http.Error(w, "subrouter is draining", http.StatusServiceUnavailable)
			return
		}
		answer.Offers, answer.Counted, err = s.offersFor(turn)
		if s.AccountRef != nil && slices.ContainsFunc(answer.Offers, func(o accountOffer) bool { return o.Standing == budget.Unread }) {
			// If nobody has looked at this box for a while, its accounts are read first, if that is
			// soon done, or a chat that they are best for goes elsewhere. That goes for one that the
			// old reading refuses too: its five hours may last by now. An account that a newer
			// reading has left unread would stay so, and no chat waits for it.
			if _, read := s.readBehind(usageStatusLastGoodTTL); read != nil {
				select {
				case <-read:
					answer.Offers, answer.Counted, err = s.offersFor(turn)
				case <-time.After(readFirst):
				}
			}
		}
		if err != nil {
			s.writeAccountSelectionUnavailable(w, turn, err)
			return
		}
	}
	encoded, err := json.Marshal(answer)
	if err != nil {
		// An empty answer would say that this box has nothing.
		s.Logger.Error("what this box could offer a chat cannot be written down", "error", err, "do", "report it: the box gets no chats from other machines meanwhile")
		http.Error(w, "the offers cannot be written down", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(encoded)
}

// agentOfTurn is the agent type under which a turn's session is kept.
func agentOfTurn(turn *http.Request) string {
	agent := session.ExtractAgentType(turn)
	return agentTypeForProviderSession(agent, providerForRequest(agent, turn.URL.Path))
}

// offersFor is this daemon's accounts as places for a turn, and who counts in them. There are none
// for a side request, which is placed nowhere.
func (s Server) offersFor(turn *http.Request) (offers []accountOffer, counted []string, err error) {
	agent, sessionID := agentOfTurn(turn), session.ExtractID(turn, s.MaxBodyBytes)
	provider := providerForRequest(agent, turn.URL.Path)
	if sideChannelRequest(provider, agent, sessionID, turn) {
		return nil, nil, nil
	}
	var here offerAnswer
	_, _, _, err = s.accountForSessionProviderWithOptions(provider, agent, sessionID, turn, accountSelectionOptions{ignoreForcedAccount: true, offers: &here})
	return here.Offers, here.Counted, err
}

// whose is the first of the sessions that is warm here.
func (s Server) whose(agent string, sessions []string) whoseAnswer {
	for _, id := range sessions {
		// A daemon that drains takes back only what it is running.
		if account, idle, _ := s.warmHere(agent, id); account != "" {
			known, _ := s.Sessions.Get(agent, id)
			if idle > 0 && !known.AnsweredAt.IsZero() {
				idle = max(idle, time.Since(known.AnsweredAt))
			}
			return whoseAnswer{Session: id, Account: account, Idle: idle, Placed: known.AnsweredAt.IsZero()}
		}
	}
	return whoseAnswer{}
}

// servedOn is the chat if it was served here on this main model within the hour.
func (s Server) servedOn(agent, id, model string) whoseAnswer {
	chat, _ := s.Sessions.Get(agent, id)
	if model = models.Main(model); chat.MainModel == model {
		return s.whose(agent, []string{id})
	}
	if at, ok := chat.Warm(time.Now())[model]; ok && at.On == "" && at.Account != "" {
		return whoseAnswer{Session: id, Account: at.Account, Idle: time.Since(at.At)}
	}
	return whoseAnswer{}
}

// offers is these accounts of this daemon as places for a turn of the session with that key,
// the best first, and a key after every login. The chats that run count as they stand, by one look that also names them, and the
// session itself does not.
func (s Server) offers(scheduler selectacct.Scheduler, candidates []accounts.Account, key string) (out []accountOffer, counted []string) {
	if len(candidates) == 0 {
		return nil, nil
	}
	if s.ActiveSessions != nil && s.Sessions != nil {
		live := s.ActiveSessions.inFlight(key)
		scheduler, counted = scheduler.WithLiveSessionCounts(live.counts(s.Sessions)), live.names()
	}
	now := time.Now()
	for _, account := range candidates {
		out = append(out, s.offerOf(scheduler, account, now))
	}
	slices.SortFunc(out, func(x, y accountOffer) int { return compareOffers(x, y, now) })
	return out, counted
}

// offerOf is one account of this daemon as a place for one more chat.
func (s Server) offerOf(scheduler selectacct.Scheduler, account accounts.Account, now time.Time) accountOffer {
	at := schedulerAccount(account)
	offer := accountOffer{Offer: scheduler.Offer(at, now), Sheds: scheduler.CapacityFailures(at.Provider, at.ID)}
	if verdict := scheduler.NewSessionVerdict(at.Provider, at.ID, now); !verdict.Takes() {
		offer.Refused = verdict.Reason
	}
	if _, dead := s.refusedLogin(account); dead {
		offer.Refused = targetRefusedAuthInvalid
	}
	return offer
}

// takes is whether the account can take the chat, and room whether it has room for it.
func (o accountOffer) takes() bool { return o.Refused == "" && o.Standing < budget.Spent }
func (o accountOffer) room() bool  { return o.Refused == "" && o.Standing == budget.Open }

// serves is whether a chat that has no other place goes on there. An account whose five hours only run low takes none while
// another one can, and then it does.
func (o accountOffer) serves() bool {
	return o.takes() || lastPlace(o.Refused) && o.Standing < budget.Spent
}

// last is whether a chat goes there only since nobody has room.
func (o accountOffer) last() bool { return !o.takes() || o.Standing >= budget.Crowded }

// way is what a turn there is paid with: Crowded for the week of any plan, then as budget.Standing has it, and Spent where no
// turn is served.
func (o accountOffer) way() budget.Standing {
	if !o.serves() {
		return budget.Spent
	}
	return max(o.Standing, budget.Crowded)
}

// lastPlace is whether an account that takes no new chat for that reason takes one that nobody else can: it has something
// left. A daemon does so with its own accounts (selectacct.Pick), and here with those of the boxes.
func lastPlace(refused string) bool {
	return refused == selectacct.VerdictAtCap || refused == selectacct.VerdictShortFloor || refused == selectacct.VerdictBurnProjection ||
		refused == selectacct.VerdictOnCredits || refused == selectacct.VerdictOnExtraUsage
}

// seenFrom is the offer as whoever chooses sees it. For an agent on its own machine the
// accounts of that machine go first of two that are as good.
func (o accountOffer) seenFrom(agentHere, own bool) accountOffer {
	if agentHere {
		o.Offer, o.away = o.Offer.SeenHere(), !own
	}
	return o
}

// compareOffers orders two offers, the better first, by one rule whoever makes them: what costs least (way), then what
// takes the chat before what only serves it, then where the provider has capacity, then the budget that is lost first,
// then the agent's own machine, then fewer chats. So whoever asks every box chooses as one
// daemon with all the accounts would.
func compareOffers(x, y accountOffer, now time.Time) int {
	last := func(yes bool) int {
		if yes {
			return 1
		}
		return 0
	}
	return cmp.Or(cmp.Compare(x.way(), y.way()), last(y.cached)-last(x.cached), last(!x.takes())-last(!y.takes()), cmp.Compare(x.Sheds, y.Sheds), budget.Compare(x.Offer, y.Offer, now),
		last(x.away)-last(y.away), cmp.Compare(x.Sessions, y.Sessions), cmp.Compare(x.ID, y.ID))
}

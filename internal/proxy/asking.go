package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// How a daemon asks the other boxes for a turn, and how long it waits for them.
//
// The laptop's log of 2026-12-26 and -27 says how long a box takes. On an ordinary line 157
// chats got their place on one in 0.67 seconds on average, and 20 more got none in the three
// seconds that they had. On a line that was full, 104 took 1.04 seconds, and 51 got none.
// Four of those were on Codex and went to a login with nothing left, while a box had six
// with a full week. So a box that is only slow is waited for:
//
//   - A turn with a place that has room, here or on a box that has answered, waits lateBox
//     for the others in all, however often it has to choose for one model. Nine in ten of
//     the 157 were through by then.
//     The box that is chosen has twice as long to take the chat.
//   - A turn without one waits until each box has answered or is silent. The front says
//     which is silent: a look has not found it (relay.Front.Ask). Most silences last
//     seconds, so one that is not yet known to be down is waited for as well. But not by a
//     turn with an account that nobody has read lately, which may have a full week, or with one
//     that goes last: once no box is merely slow and lateBox is over, it goes there.
//   - No turn waits longer than relay.AskFor, whatever its kind. The front gives a
//     connection up after the same minute without a sign of life. A Codex socket has to
//     get its answer here, since a front holds none. The owner agreed on 2026-12-27 that
//     one waits up to a minute.
//
// After that the chat goes to what there is, an account with nothing left included. Codex
// goes on there with its credits, and the owner is "fine spending those" (2026-12-27).
const lateBox = 2 * time.Second

// readBy is how often a turn that waits looks whether the accounts here have been read by now. A
// lid that opens finds each reading old, and the new ones come within seconds.
const readBy = time.Second

// heardBox is what one box has said about a turn.
type heardBox struct {
	peer *RemotePool
	is   hearing
	offerAnswer
	// at is when it was asked: chats that this daemon has sent there since are not in it.
	at   time.Time
	took time.Duration   // until it answered
	back <-chan struct{} // closed once a silent box can be asked again
	why  error           // there is no answer
	// old: it has refused the chat on one of its offers since. The others stand if there is
	// no time to ask it again.
	old bool
}

type hearing int

const (
	noWord   hearing = iota // it has not answered yet
	silent                  // it is not there, and may be back any moment
	answered                // it has
	lost                    // nobody waits for its answer
)

func (h heardBox) String() string {
	if h.is == noWord {
		h.took = time.Since(h.at)
	}
	words := h.peer.name() + " " + [...]string{"has not answered", "is silent", "answered", "is not waited for"}[h.is] + " after " + h.took.Round(time.Millisecond).String()
	if h.why != nil {
		words += " (" + h.why.Error() + ")"
	}
	return words
}

func (h heardBox) hasRoom() bool { return slices.ContainsFunc(h.Offers, accountOffer.room) }

// bestStanding is the best among accounts that take the turn, Spent for none, for how long it waits for the boxes. One that goes
// last counts as one that nobody has read: the turn goes there only once no box is merely slow. Else each chat on a full line
// would begin there, and send all of its text over that line.
func bestStanding(offers []accountOffer) budget.Standing {
	best := budget.Spent
	for _, offer := range offers {
		if offer.Last {
			offer.Standing = max(offer.Standing, budget.Unread)
		}
		if offer.takes() {
			best = min(best, offer.Standing)
		}
	}
	return best
}

// questionFor describes the turn of a session to other boxes. model is what the turn asks
// for once this daemon has had its say about that, and the sessions are the names that a
// box may know it by.
func (s Server) questionFor(r *http.Request, agentType, sessionID, model string, sessions []string) offerQuestion {
	header := s.headerForPeer(r, agentType, sessionID)
	if model != "" {
		header.Set("X-Subrouter-Model", model)
	}
	if websocket.IsWebSocketUpgrade(r) {
		header.Set("Connection", "Upgrade")
		header.Set("Upgrade", "websocket")
	}
	return offerQuestion{placement: placement{Method: r.Method, URL: r.URL.RequestURI(), Header: header}, Sessions: sessions}
}

// askPeer puts a question to a peer, over the front's connections.
func (s Server) askPeer(ctx context.Context, p *RemotePool, path string, question any) (*relay.Answer, error) {
	encoded, err := json.Marshal(question)
	if err != nil {
		return nil, err
	}
	return s.Front.Ask(ctx, p.forFront(), path, encoded)
}

// waitsUntil is until when a turn waits for the boxes.
func waitsUntil(r *http.Request) time.Time {
	until := time.Now().Add(lateBox)
	if turn := relayTurnOf(r.Context()); turn != nil && turn.came.Add(relay.AskFor()).After(until) {
		return turn.came.Add(relay.AskFor())
	}
	return until
}

// askBox asks one of them, once.
func (s Server) askBox(ctx context.Context, p *RemotePool, question offerQuestion) (said heardBox) {
	said = heardBox{peer: p, is: lost, at: time.Now()}
	defer func() { said.took = time.Since(said.at) }()
	answer, err := s.askPeer(ctx, p, offerPath, question)
	switch {
	case err != nil:
		if said.why, said.back = err, p.forFront().Back(); said.back != nil {
			said.is = silent
		}
	case answer.Status != http.StatusNotFound && p.refusal.Heard(answer.Status, answer.Header, time.Now()),
		answer.Status == http.StatusNotFound && p.refusal.Stands(time.Now()): // the question is not there for a caller that the box does not know
		said.why = errors.New("it does not take this machine's token")
		if !p.refusal.Lasts(time.Now()) { // it may just be reading its list of tokens again
			again, open := context.WithTimeout(ctx, lateBox)
			context.AfterFunc(again, open)
			said.is, said.back = silent, again.Done()
		}
	case answer.Status == http.StatusNotFound:
		said.why = errors.New("it answers no such question: its build is older, or this machine's token may not ask there")
	case answer.Status != http.StatusOK:
		said.why = fmt.Errorf("it answered %d", answer.Status)
	default:
		if said.is, said.why = answered, json.Unmarshal(answer.Body, &said.offerAnswer); said.why != nil {
			said.is, said.offerAnswer = lost, offerAnswer{}
		}
	}
	return said
}

// askBoxes asks the peers at once what they offer the turn. waited is how long the turn has
// waited for boxes before, for the same model, here what this daemon has for it itself now, and
// enough, if given, ends the wait at an answer.
func (s Server) askBoxes(ctx context.Context, waited time.Duration, until time.Time, peers []*RemotePool, question offerQuestion, here func() budget.Standing, enough func(heardBox) bool) []heardBox {
	heard := make([]heardBox, len(peers))
	for i, p := range peers {
		heard[i] = heardBox{peer: p, at: time.Now()}
	}
	var read time.Time
	best := budget.Standing(-1)
	// Once for each reading: a look at accounts whose last one is older starts another.
	standing := func() budget.Standing {
		if at := s.SchedulerRef.UpdatedAt(); best < 0 || !at.Equal(read) {
			read, best = at, here()
		}
		return best
	}
	if waited >= lateBox && standing() == budget.Open {
		return heard
	}
	ctx, stop := context.WithDeadline(ctx, until)
	defer stop()
	progressOf(ctx).at(phaseAsking, "")
	defer progressOf(ctx).at(phaseRouting, "")
	type word struct {
		heardBox
		of int
	}
	words := make(chan word)
	for i, p := range peers {
		go func() {
			for {
				said := s.askBox(ctx, p, question)
				select {
				case words <- word{said, i}:
				case <-ctx.Done():
					return
				}
				select {
				case <-said.back: // for a nil one this waits until the turn needs nobody
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	are := func(is hearing) bool { return slices.ContainsFunc(heard, func(h heardBox) bool { return h.is == is }) }
	late, overdue := time.After(lateBox-waited), false
	for are(noWord) || are(silent) {
		if overdue || !are(noWord) {
			has := standing()
			for _, h := range heard {
				has = min(has, bestStanding(h.Offers))
			}
			if has == budget.Open || has == budget.Unread && overdue && !are(noWord) {
				break
			}
			if has == budget.Unread && late == nil {
				late = time.After(readBy)
			}
		}
		select {
		case said := <-words:
			if heard[said.of] = said.heardBox; said.is == answered && enough != nil && enough(said.heardBox) {
				return heard
			}
		case <-late:
			late = nil
			if overdue {
				continue
			}
			overdue = true
			if turn := relayTurnOf(ctx); turn != nil && turn.body != nil {
				turn.body.ask(turn.body.say) // on this goroutine, where this box may write to the front
				go turn.body.read()          // net/http hears that the agent has left only once it has the body
			}
		case <-ctx.Done():
			return heard
		}
	}
	return heard
}

// hear asks the boxes that have not answered this turn yet for the ranking's model. here is
// what the accounts are that it ranks on this machine.
func (c *crossPoolRanking) hear(here func() budget.Standing) {
	model := c.model()
	known, r := slices.Clone(c.turn.heard[model]), c.request
	of := func(p *RemotePool) int { return slices.IndexFunc(known, func(h heardBox) bool { return h.peer == p }) }
	var ask []*RemotePool
	for _, p := range c.server.peers() {
		if i := of(p); i >= 0 && !known[i].old && known[i].is != noWord && known[i].is != silent {
			continue
		}
		if !c.turn.peerDown(p.name()) && p.handsTo(r.Context()) {
			ask = append(ask, p)
		}
	}
	if len(ask) > 0 {
		agent, sessionID, _ := strings.Cut(c.turn.turnPlacement().session(), ":")
		if agent == "" {
			agent, sessionID = agentOfTurn(r), session.ExtractID(r, c.server.MaxBodyBytes)
		}
		defer func(began time.Time) { c.turn.waited[model] += time.Since(began) }(time.Now())
		question := c.server.questionFor(r, agent, sessionID, model, nil)
		if c.turn.released && !c.turn.failedBefore() {
			question.Served = sessionID
		}
		current := slices.DeleteFunc(slices.Clone(known), func(h heardBox) bool { return h.old })
		for _, h := range c.server.askBoxes(r.Context(), c.turn.waited[model], waitsUntil(r), ask, question, func() budget.Standing {
			best := here()
			for _, place := range c.offered(current) {
				best = min(best, bestStanding([]accountOffer{place.Offer}))
			}
			return best
		}, nil) {
			switch i := of(h.peer); {
			case i < 0:
				known = append(known, h)
			case h.is != noWord: // else what it said before stands
				known[i] = h
			}
		}
	}
	c.turn.heard[model] = known
	c.considered, c.measured = len(known), slices.ContainsFunc(known, func(h heardBox) bool { return h.is == answered })
}

const fableUnheard = "boxes_unheard:fable"

// mayHaveFable: a box has not said whether it has Fable left, and is not known to be down.
// Only an answer may say that none has, or the turn becomes Opus and its chat loses its cache
// (2026-11-29: 371 turns in five hours, while a box had most of a Fable meter). The front
// brings the turn again meanwhile, and knows within three minutes that a box is down.
func (t *remotePoolTurn) mayHaveFable(r *http.Request) bool {
	if !heldByAHold(r) || time.Now().After(t.until.Add(2*relay.AskFor())) {
		return false
	}
	for model, heard := range t.heard {
		if _, standsIn := models.StandIn(model); standsIn && slices.ContainsFunc(heard, func(h heardBox) bool { return h.is == noWord || h.is == silent }) {
			return true
		}
	}
	return false
}

// model is the one that the turn asks for, or the quota pool that it is ranked on once the
// daemon has changed that.
func (c *crossPoolRanking) model() string {
	model := session.ExtractModel(c.request, c.server.MaxBodyBytes)
	if c.provider == accounts.ProviderClaude && models.Pool(model) != c.poolModel {
		return c.poolModel
	}
	return model
}

// offered is each account of the boxes heard that can take the turn, with the chats that
// this daemon has sent there since it asked: their box may not have counted them yet.
func (c *crossPoolRanking) offered(heard []heardBox) (places []crossPoolCandidate) {
	here := callerIsHere(c.request)
	for _, h := range heard {
		if c.turn.peerDown(h.peer.name()) {
			continue
		}
		for _, offer := range h.Offers {
			if !offer.serves() || c.turn.excluded(h.peer.name(), offer.ID) {
				continue
			}
			placed := c.turn.placedSince(h.peer.name(), string(c.provider), offer.ID, h.at, h.Counted)
			offer.Offer = offer.With(placed)
			offer.Wished = offer.ID == c.turn.wished && !offer.last()
			places = append(places, crossPoolCandidate{Peer: h.peer, Account: offer.ID, Offer: offer.seenFrom(here, false), Placed: placed})
		}
	}
	return places
}

// place chooses among this daemon's accounts and what the boxes have offered. Its own best
// one is the one that it takes a chat on without any box. It also says how many the boxes
// have offered.
func (c *crossPoolRanking) place(scheduler selectacct.Scheduler, local []accounts.Account) (crossPoolPlacement, int, error) {
	now, here := time.Now(), callerIsHere(c.request)
	heard := c.turn.heard[c.model()]
	if i := slices.IndexFunc(heard, func(h heardBox) bool {
		return h.Session != "" && c.turn.released && !c.turn.excluded(h.peer.name(), h.Account)
	}); i >= 0 {
		const why = "it has the chat's cache for this model"
		there := &crossPoolCandidate{Peer: heard[i].peer, Account: heard[i].Account}
		return crossPoolPlacement{Peer: there, BestPeer: there, Why: why, Clause: why}, 1, nil
	}
	places := c.offered(heard)
	if c.roomOnly {
		places = slices.DeleteFunc(places, func(place crossPoolCandidate) bool { return place.Offer.last() })
	}
	var home relay.Place
	if agent, chat, _ := strings.Cut(c.turn.turnPlacement().session(), ":"); c.server.Sessions != nil {
		home = c.server.livesAt(agent, chat)
	}
	for i, place := range places {
		places[i].Offer.cached = place.Offer.way() > budget.Crowded && home.Box == place.Peer.name() && home.Account == place.Account
	}
	slices.SortStableFunc(places, func(x, y crossPoolCandidate) int { return compareOffers(x.Offer, y.Offer, now) })
	out, err := placeHere(scheduler, local)
	if len(places) == 0 || err != nil && !errors.Is(err, selectacct.ErrNoAccounts) {
		return out, len(places), err
	}
	out.BestPeer = &places[0]
	places[0].RoomElsewhere = len(places) > 1 && slices.ContainsFunc(places[1:], func(p crossPoolCandidate) bool { return p.Peer != places[0].Peer && p.Offer.room() && !p.Offer.Last })
	runnerUp := 1
	if best := places[0]; out.HasLocal {
		own := c.server.offerOf(scheduler, out.Account, now).seenFrom(here, true)
		places[0].RoomElsewhere = places[0].RoomElsewhere || own.room() && !own.Last
		if compareOffers(own, best.Offer, now) <= 0 {
			out.Clause, out.RunnerUp = own.Why(now), best.String()
			return out, len(places), nil
		}
		if len(places) == 1 || compareOffers(own, places[1].Offer, now) <= 0 {
			runnerUp, out.RunnerUp = 0, out.Account.ID
		}
	}
	if runnerUp > 0 && len(places) > 1 {
		out.RunnerUp = places[1].String()
	}
	out.Local, out.Peer = false, &places[0]
	out.Why = places[0].Offer.Why(now)
	out.Clause = out.Why
	return out, len(places), nil
}

// attempted is what the attempt on a place has to know of the choice.
type attempted struct {
	// crowded: for want of a place with room it has its number of chats, or runs low (placement.Crowded).
	crowded bool
	// elsewhere: another place has room, so its box is not waited for as long.
	elsewhere bool
}

type attemptedKey struct{}

func attemptedOf(ctx context.Context) attempted {
	a, _ := ctx.Value(attemptedKey{}).(attempted)
	return a
}

func attemptOn(r *http.Request, place crossPoolCandidate) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), attemptedKey{},
		attempted{crowded: place.Offer.last(), elsewhere: place.RoomElsewhere}))
}

// standingHere is what this daemon has for the turn itself. The account that its launch names, which no question says, does not go
// last for it.
func (s Server) standingHere(ctx context.Context, question offerQuestion, named string) budget.Standing {
	turn, err := question.request(ctx, "")
	if err != nil {
		return budget.Spent
	}
	offers, _, _ := s.offersFor(turn)
	for i := range offers {
		offers[i].Last = offers[i].Last && offers[i].ID != named
	}
	return bestStanding(offers)
}

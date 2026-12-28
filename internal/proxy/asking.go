package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/budget"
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
//     for the others. Nine in ten of the 157 were through by then.
//     The box that is chosen has twice as long to take the chat.
//   - A turn without one waits until each box has answered or is silent. The front says
//     which is silent: a look has not found it (relay.Front.Ask). Most silences last
//     seconds, so one that is not yet known to be down is waited for as well.
//   - No turn waits longer than relay.AskFor, whatever its kind. The front gives a
//     connection up after the same minute without a sign of life. A Codex socket has to
//     get its answer here, since a front holds none. The owner agreed on 2026-12-27 that
//     one waits up to a minute.
//
// After that the chat goes to what there is, an account with nothing left included. Codex
// goes on there with its credits, and the owner is "fine spending those" (2026-12-27).
const lateBox = 2 * time.Second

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
	page AdminSnapshot   // of an older one
}

type hearing int

const (
	noWord   hearing = iota // it has not answered yet
	silent                  // it is not there, and may be back any moment
	answered                // it has
	older                   // its build does not know the question, or no front goes there
	lost                    // nobody waits for its answer
)

func (h heardBox) String() string {
	words := h.peer.name() + " " + [...]string{"has not answered", "is silent", "answered", "is older", "is not waited for"}[h.is] + " after " + h.took.Round(time.Millisecond).String()
	if h.why != nil {
		words += " (" + h.why.Error() + ")"
	}
	return words
}

func (h heardBox) hasRoom() bool { return slices.ContainsFunc(h.Offers, accountOffer.room) }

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

// askPeer puts a question to a peer, over the front's connections if it can go there.
func (s Server) askPeer(ctx context.Context, p *RemotePool, path string, question any) (*relay.Answer, error) {
	encoded, err := json.Marshal(question)
	if err != nil {
		return nil, err
	}
	if box := p.forFront(); s.Front != nil && box != nil {
		return s.Front.Ask(ctx, box, path, encoded)
	}
	if err := p.checkAwake(ctx); err != nil {
		return nil, err
	}
	return p.ask(ctx, path, encoded)
}

// waitsUntil is until when a turn waits for the boxes.
func waitsUntil(r *http.Request) time.Time {
	until := time.Now().Add(lateBox)
	if turn := relayTurnOf(r.Context()); turn != nil && turn.came.Add(relay.AskFor).After(until) {
		return turn.came.Add(relay.AskFor)
	}
	return until
}

// askBox asks one of them, once.
func (s Server) askBox(ctx context.Context, p *RemotePool, question offerQuestion) (said heardBox) {
	said = heardBox{peer: p, is: older, at: time.Now()}
	defer func() {
		if said.took = time.Since(said.at); said.is == older {
			said.page = p.usageForDecision(time.Now().Add(remotePoolDecisionFetchBudget))
		}
	}()
	if time.Now().UnixNano() < p.noOffersUntil.Load() {
		return said
	}
	answer, err := s.askPeer(ctx, p, offerPath, question)
	switch {
	case err != nil && p.forFront() == nil:
		said.why = err // no front goes there, so the turn itself finds out what is wrong
	case err != nil:
		if said.is, said.why, said.back = lost, err, p.forFront().Back(); said.back != nil {
			said.is = silent
		}
	case answer.Status != http.StatusNotFound && p.refusal.Heard(answer.Status, answer.Header, time.Now()),
		answer.Status == http.StatusNotFound && p.refusal.Stands(time.Now()): // the question is not there for a caller that the box does not know
		said.is, said.why = lost, errors.New("it does not take this machine's token")
		if !p.refusal.Lasts(time.Now()) { // it may just be reading its list of tokens again
			again, open := context.WithTimeout(ctx, lateBox)
			context.AfterFunc(again, open)
			said.is, said.back = silent, again.Done()
		}
	case answer.Status == http.StatusNotFound:
		p.noOffersUntil.Store(time.Now().Add(noHandoverPause).UnixNano())
	case answer.Status != http.StatusOK:
		said.is, said.why = lost, fmt.Errorf("it answered %d", answer.Status)
	default:
		if said.is, said.why = answered, json.Unmarshal(answer.Body, &said.offerAnswer); said.why != nil {
			said.is, said.offerAnswer = lost, offerAnswer{}
		}
	}
	return said
}

// askBoxes asks the peers at once what they offer the turn. room is whether this daemon has
// a place with room itself, and enough, if given, ends the wait at an answer.
func (s Server) askBoxes(ctx context.Context, until time.Time, peers []*RemotePool, question offerQuestion, room func() bool, enough func(heardBox) bool) []heardBox {
	ctx, stop := context.WithDeadline(ctx, until)
	defer stop()
	type word struct {
		heardBox
		of int
	}
	words, heard := make(chan word), make([]heardBox, len(peers))
	for i, p := range peers {
		heard[i] = heardBox{peer: p, at: time.Now()}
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
	room = sync.OnceValue(room)
	late, overdue := time.After(lateBox), false
	for are(noWord) || are(silent) {
		if (overdue || !are(noWord)) && (slices.ContainsFunc(heard, heardBox.hasRoom) || room()) {
			break
		}
		select {
		case said := <-words:
			if heard[said.of] = said.heardBox; said.is == answered && enough != nil && enough(said.heardBox) {
				return heard
			}
		case <-late:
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

// hear asks the boxes that have not answered this turn yet for the ranking's model. room is
// whether one of the accounts that it ranks here has room.
func (c *crossPoolRanking) hear(room func() bool) {
	model := c.model()
	known, r := c.turn.heard[model], c.request
	var ask []*RemotePool
	for _, p := range c.server.peers() {
		if i := slices.IndexFunc(known, func(h heardBox) bool { return h.peer == p }); i >= 0 {
			if known[i].is != noWord && known[i].is != silent {
				continue
			}
			known = slices.Delete(slices.Clone(known), i, i+1)
		}
		if !c.turn.peerDown(p.name()) && (p.forFront() != nil && c.server.peerOpenTo(p, r) || c.turn.peerUsable(c.server, p, r)) {
			ask = append(ask, p)
		}
	}
	if len(ask) > 0 {
		agent, sessionID, _ := strings.Cut(c.turn.turnPlacement().session(), ":")
		if agent == "" {
			agent, sessionID = agentOfTurn(r), session.ExtractID(r, c.server.MaxBodyBytes)
		}
		defer func(began time.Time) { c.turn.waited += time.Since(began) }(time.Now())
		known = append(known, c.server.askBoxes(r.Context(), waitsUntil(r), ask, c.server.questionFor(r, agent, sessionID, model, nil), func() bool {
			return slices.ContainsFunc(c.offered(known), func(place crossPoolCandidate) bool { return place.Offer.room() }) || room()
		}, nil)...)
	}
	c.turn.heard[model] = known
	c.considered, c.measured = len(known), slices.ContainsFunc(known, func(h heardBox) bool { return h.is == answered })
	c.snapshots = nil
	for _, h := range known {
		if h.is == older {
			c.snapshots = append(c.snapshots, crossPoolPeerSnapshot{peer: h.peer, snapshot: h.page})
		}
	}
}

const fableUnheard = "boxes_unheard:fable"

// mayHaveFable: a box has not said whether it has Fable left, and is not known to be down.
// Only an answer may say that none has, or the turn becomes Opus and its chat loses its cache
// (2026-11-29: 371 turns in five hours, while a box had most of a Fable meter). The front
// brings the turn again meanwhile, and knows within three minutes that a box is down.
func (t *remotePoolTurn) mayHaveFable(r *http.Request) bool {
	if !heldByAHold(r) || time.Now().After(t.until.Add(2*relay.AskFor)) {
		return false
	}
	for model, heard := range t.heard {
		if claudePoolModel(model) == agentclaude.FableFeature && slices.ContainsFunc(heard, func(h heardBox) bool { return h.is == noWord || h.is == silent }) {
			return true
		}
	}
	return false
}

// model is the one that the turn asks for, or the quota pool that it is ranked on once the
// daemon has changed that.
func (c *crossPoolRanking) model() string {
	model := session.ExtractModel(c.request, c.server.MaxBodyBytes)
	if c.provider == accounts.ProviderClaude && claudePoolModel(model) != c.poolModel {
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
			if !offer.takes() || c.turn.excluded(h.peer.name(), offer.ID) {
				continue
			}
			placed := c.turn.placedSince(h.peer.name(), string(c.provider), offer.ID, h.at)
			offer.Offer = offer.With(placed)
			places = append(places, crossPoolCandidate{Peer: h.peer, Account: offer.ID, Provider: accountProviderFor(c.provider),
				Offer: offer.seenFrom(here, false), Reason: offer.Standing.String(), Placed: placed})
		}
	}
	return places
}

// place chooses among this daemon's accounts and what the boxes have offered. Its own best
// one is the one that it takes a chat on without any box.
func (c *crossPoolRanking) place(scheduler selectacct.Scheduler, local []accounts.Account) (crossPoolPlacement, []crossPoolCandidate, error) {
	now, here := time.Now(), callerIsHere(c.request)
	places := append(c.offered(c.turn.heard[c.model()]), c.olderPlaces(scheduler, len(local) == 0)...)
	if c.targetedOnly && !c.crowdedToo && len(local) == 0 {
		// An account here can take the chat after this, and may have room.
		places = slices.DeleteFunc(places, func(place crossPoolCandidate) bool { return place.Offer.Standing == budget.Crowded })
	}
	slices.SortStableFunc(places, func(x, y crossPoolCandidate) int { return compareOffers(x.Offer, y.Offer, now) })
	out, err := placeAcrossPools(scheduler, local, nil)
	if len(places) == 0 || err != nil && !errors.Is(err, selectacct.ErrNoAccounts) {
		return out, places, err
	}
	out.BestPeer = &places[0]
	places[0].RoomElsewhere = len(places) > 1 && slices.ContainsFunc(places[1:], func(p crossPoolCandidate) bool { return p.Peer != places[0].Peer && p.Offer.room() })
	runnerUp := 1
	if best := places[0]; out.HasLocal {
		own := c.server.offerOf(scheduler, out.Account, now).seenFrom(here, true)
		places[0].RoomElsewhere = places[0].RoomElsewhere || own.room()
		if compareOffers(own, best.Offer, now) <= 0 {
			if out.Clause, out.RunnerUp = own.Why(now), crossPoolCandidateLabel(best); here {
				out.Clause += "; this machine's own counts double"
			}
			return out, places, nil
		}
		if len(places) == 1 || compareOffers(own, places[1].Offer, now) <= 0 {
			runnerUp, out.RunnerUp = 0, out.Account.ID
		}
	}
	if runnerUp > 0 && len(places) > 1 {
		out.RunnerUp = crossPoolCandidateLabel(places[1])
	}
	out.Local, out.Peer = false, &places[0]
	out.Why = places[0].Offer.Why(now)
	out.Clause = out.Why
	return out, places, nil
}

// attempted is what the attempt on a place has to know of the choice.
type attempted struct {
	// crowded: for want of a place with room it has its number of chats (placement.Crowded).
	crowded bool
	// elsewhere: another place has room, so its box is not waited for as long.
	elsewhere bool
}

type attemptedKey struct{}

func attemptedOf(ctx context.Context) attempted {
	a, _ := ctx.Value(attemptedKey{}).(attempted)
	return a
}

// attemptOn is an attempt on a place, and the account that its box is to take the chat on. A
// turn that is passed on has no word for a crowded one, so there the box chooses.
func attemptOn(r *http.Request, place crossPoolCandidate) (*http.Request, string) {
	a := attempted{crowded: place.Offer.Standing == budget.Crowded, elsewhere: place.RoomElsewhere}
	if a.crowded && !place.Peer.handsTo(r.Context()) {
		return r, ""
	}
	return r.WithContext(context.WithValue(r.Context(), attemptedKey{}, a)), place.Account
}

// hasRoom is whether this daemon has a place with room for the turn itself.
func (s Server) hasRoom(ctx context.Context, question offerQuestion) bool {
	turn, err := question.request(ctx, "")
	if err != nil {
		return false
	}
	offers, _ := s.offersFor(turn)
	return slices.ContainsFunc(offers, accountOffer.room)
}

// Until every box answers the question: an older one is ranked by its usage page, and what
// all the pages would have said is logged beside each choice.

// olderPlaces is what the pages of the boxes that do not know the question say that they
// would offer.
func (c *crossPoolRanking) olderPlaces(scheduler selectacct.Scheduler, alone bool) []crossPoolCandidate {
	if len(c.snapshots) == 0 {
		return nil
	}
	places, _, _ := c.candidatesOf(c.snapshots)
	places = append(places, c.unreadPeers()...)
	if c.crowdedToo && alone && len(places) == 0 {
		places = c.crowdedPeers()
	}
	merged, _, _ := mergeAcrossPools(scheduler.WithEqualPools(), nil, places)
	for i, place := range places {
		offer := accountOffer{Offer: merged.Offer(place.placeholder(""), time.Now())}
		offer.ID = place.Account
		places[i].Offer = offer.seenFrom(callerIsHere(c.request), false)
	}
	return places
}

// placeByCopies is where the usage pages of the boxes alone would have put the chat, as
// they were read last.
func (c *crossPoolRanking) placeByCopies(scheduler selectacct.Scheduler, local []accounts.Account) crossPoolPlacement {
	var pages []crossPoolPeerSnapshot
	for _, p := range c.server.peers() {
		if !c.turn.peerDown(p.name()) && c.server.peerOpenTo(p, c.request) {
			pages = append(pages, crossPoolPeerSnapshot{peer: p, snapshot: p.usageForDecision(time.Time{})})
		}
	}
	peers, _, _ := c.candidatesOf(pages)
	placement, _ := placeAcrossPools(scheduler, local, peers)
	return placement
}

// logBoth writes both choices down, and how long each box took to answer.
func (c *crossPoolRanking) logBoth(byOffers, byCopies crossPoolPlacement) {
	if c.server.Logger == nil || len(c.turn.heard[c.model()]) == 0 {
		return
	}
	label := func(p crossPoolPlacement) string {
		if p.Peer != nil {
			return crossPoolCandidateLabel(*p.Peer)
		}
		return p.Account.ID
	}
	var took []string
	for _, h := range c.turn.heard[c.model()] {
		took = append(took, h.String())
	}
	c.server.Logger.Info("placement by offers and by copies", "session", c.turn.turnPlacement().session(), "by_offers", label(byOffers), "by_copies", label(byCopies),
		"same", label(byOffers) == label(byCopies), "why", byOffers.Why, "why_copies", byCopies.Why, "waited", c.turn.waited.Round(time.Millisecond).String(), "boxes", strings.Join(took, ", "))
}

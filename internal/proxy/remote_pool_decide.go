package proxy

import (
	"cmp"
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/selectacct"
)

// Cross-pool placement (PATCHES §31; owner rules P1-P9, design D2-D7).
//
// ONE ranking decides where a session goes, over everything this daemon can
// see: its own accounts, and what every box offers of its own for this turn
// (asking.go). An offer is a budget.Offer whoever makes it, and compareOffers is
// the one order. With no boxes it is exactly this daemon's own pick.
//
// Every re-rank site calls it: a new session, a cold session (P9, from
// migrateIdleSessionAcross), a forced switch (P8: a hold ended by force, a refusal)
// and a refusal recompute (P6). Stickiness -- the warm rule, eviction,
// forced-vs-transient, the per-provider cold rules (selection_policy.go) -- decides
// only WHETHER a session re-ranks; it never ranks.
//
// The winner is targeted (X-Subrouter-Target-Account): its box takes the chat on
// exactly that account or refuses, and a refusal recomputes over what is left, at
// most remotePoolMaxTargetRefusals failed attempts per turn, then local.

// remotePoolTurn is one client request's cross-pool state (P6/D4), shared by
// every entry point that can give the chat to a box -- the held turn, the decision,
// the no-account chain and the transport stage -- so the refusal bound is per TURN,
// not per entry point.
type remotePoolTurn struct {
	mu           sync.Mutex
	failed       map[remotePoolTargetKey]string // (peer, account) refused or failed this turn -> reason
	downPeers    map[string]bool                // boxes that are asked for nothing more this turn
	attempts     int                            // failed attempts; bound remotePoolMaxTargetRefusals
	forcedSwitch bool                           // a hold ended by force: re-rank the local pin too
	lastRefused  remotePoolTargetKey            // for the recompute log line
	lastReason   string
	// mainModelRelease: this turn released its session on a main model
	// change (PATCHES §114), not yet logged.
	mainModelRelease *mainModelRelease
	// released: the same, for the question to the boxes. One that served the chat on
	// this model within the hour has its cache, and says so.
	released bool
	// placement is the turn's placement in flight (PATCHES §117): every
	// ranking of the turn records where it placed the session. Nil for a turn
	// that places nothing.
	placement *turnPlacement
	// heard is what the boxes have offered the turn, by the model that they were asked
	// for. until is how long it waits for one that is slow or away (asking.go).
	heard  map[string][]heardBox
	until  time.Time
	waited time.Duration // for them so far
}

type remotePoolTargetKey struct{ Peer, Account string }

func newRemotePoolTurn(ctx context.Context) *remotePoolTurn {
	t := &remotePoolTurn{failed: map[remotePoolTargetKey]string{}, downPeers: map[string]bool{}, heard: map[string][]heardBox{}}
	if brought := relayTurnOf(ctx); brought != nil {
		t.heard[brought.heardModel], t.waited, t.until = brought.heard, brought.waited, brought.came.Add(relay.AskFor)
	}
	return t
}

// forget has the peer asked anew before the next choice: what it offered no longer holds.
func (t *remotePoolTurn) forget(p *RemotePool) {
	for model, heard := range t.heard {
		t.heard[model] = slices.DeleteFunc(slices.Clone(heard), func(h heardBox) bool { return h.peer == p })
	}
}

func (t *remotePoolTurn) excluded(peer, account string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.downPeers[peer] {
		return true
	}
	_, failed := t.failed[remotePoolTargetKey{peer, account}]
	return failed
}

func (t *remotePoolTurn) peerDown(peer string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.downPeers[peer]
}

// recordFailure books one failed attempt. A box that has not answered, or that declined
// whole, is left out for the rest of the turn; a refusal leaves out only that account. A
// box that has not answered does not count toward the bound, so each costs at most one
// wait a turn and every box gets asked.
func (t *remotePoolTurn) recordFailure(peer, account string, out handing) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !out.silent {
		t.attempts++
	}
	key := remotePoolTargetKey{peer, account}
	t.failed[key] = out.why.Reason
	if out.silent || out.why.Reason == peerDeclined || account == "" {
		t.downPeers[peer] = true
	}
	t.lastRefused, t.lastReason = key, out.why.Reason
}

// failedBefore reports a turn on which a peer account already failed, so the next
// decision line is a recompute and names what failed (D6).
func (t *remotePoolTurn) failedBefore() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.failed) > 0
}

func (t *remotePoolTurn) boundReached() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.attempts >= remotePoolMaxTargetRefusals
}

// crossPoolCandidate is one account of a box that competes in the ranking.
type crossPoolCandidate struct {
	Peer    *RemotePool
	Account string
	// Offer is what its box says that it would give the turn, as this daemon's agent sees it.
	Offer accountOffer
	// RoomElsewhere: another machine's account has room too.
	RoomElsewhere bool
	// Placed is how many of this daemon's placements in flight on the account the box
	// may not have counted: they are in Offer (PATCHES §117).
	Placed int
}

// crossPoolPlacement is the ranking's answer.
type crossPoolPlacement struct {
	// Local: an account of this daemon won; Account is it.
	Local bool
	// Account is the local winner, or -- when a peer won -- the best LOCAL
	// account, which is what serves the turn if every peer attempt fails.
	Account  accounts.Account
	HasLocal bool
	// Peer is the winner when !Local; BestPeer the best-ranked peer candidate
	// either way (it names the peer_* fields of the decision log).
	Peer     *crossPoolCandidate
	BestPeer *crossPoolCandidate
	// Why is what spoke for the winner, for a person who asks. Clause says the same in
	// the decision log, over RunnerUp, the candidate ranked second: a local account ID or
	// "<peer>/<account>". Both are empty when no peer competed.
	Why      string
	Clause   string
	RunnerUp string
}

func (p crossPoolPlacement) winner() string {
	if p.Peer != nil {
		return p.Peer.Account
	}
	return p.Account.ID
}

func (c crossPoolCandidate) String() string { return c.Peer.name() + "/" + c.Account }

// placeHere is this daemon's own pick among its accounts, on the scheduler that selection
// built for this request: ForModel narrowed, with live debits, session counts and reserves.
func placeHere(scheduler selectacct.Scheduler, local []accounts.Account) (crossPoolPlacement, error) {
	picked, err := scheduler.Pick(SchedulerAccounts(local))
	if err != nil {
		return crossPoolPlacement{}, err
	}
	i := slices.IndexFunc(local, func(a accounts.Account) bool {
		return a.ID == picked.ID && accountProviderFor(a.Provider) == picked.Provider
	})
	if i < 0 {
		return crossPoolPlacement{}, errUnknownPickedAccount(picked.ID)
	}
	return crossPoolPlacement{Local: true, Account: local[i], HasLocal: true, Why: scheduler.Offer(picked, time.Now()).Why(time.Now())}, nil
}

type errUnknownPickedAccount string

func (e errUnknownPickedAccount) Error() string {
	return "scheduler returned unknown account " + strconv.Quote(string(e))
}

// --- the per-turn ranking -----------------------------------------------------

// Why selection kept a session where it is without ranking it, for the
// decision log (P9: the log must say warm or cold, never "warm" for a cold
// session).
const (
	crossPoolKeptWarm         = "session is warm on its account; staying local"
	crossPoolKeptColdRetained = "cold session retained on its account by its provider's rule; not re-ranked"
	crossPoolNotRanked        = "selection did not rank this turn; staying local"
)

// crossPoolRanking carries one turn's ranking inputs so every recompute is the
// SAME ranking with the failed candidates removed. Built by the handler only
// when this turn may go to a peer at all; nil everywhere else, which makes
// every ranking a zero-peer one.
type crossPoolRanking struct {
	server    Server
	request   *http.Request
	provider  accounts.Provider
	poolModel string
	turn      *remotePoolTurn

	// roomOnly leaves out a box's account that has its number of chats: one here may
	// have room yet, and takes the chat after this. It is set for a chat that lost its box.
	roomOnly bool

	// Set by the last ranking selection ran.
	ranked       bool
	scheduler    selectacct.Scheduler
	local        []accounts.Account
	placement    crossPoolPlacement
	candidates   int
	considered   int
	measured     bool
	kept         string
	sessionState string

	// localStart is selection's pick while a peer's account is tried first:
	// it is noted if the turn comes back to it (noteDeferredLocalSession).
	localStart *deferredLocalStart
}

func (s Server) newCrossPoolRanking(r *http.Request, provider accounts.Provider, poolModel string, turn *remotePoolTurn) *crossPoolRanking {
	return &crossPoolRanking{server: s, request: r, provider: provider, poolModel: poolModel, turn: turn}
}

// keep records that selection kept the session without ranking it. Nil-safe:
// selection calls it whether or not this turn may go to a peer.
func (c *crossPoolRanking) keep(reason, state string) {
	if c == nil {
		return
	}
	c.kept, c.sessionState = reason, state
}

func (c *crossPoolRanking) rankedAlready() bool {
	return c != nil && c.ranked
}

// invalidate forgets a ranking whose selection then failed: the turn is no
// longer placed by it.
func (c *crossPoolRanking) invalidate() {
	if c == nil {
		return
	}
	c.ranked = false
	c.kept = ""
}

// rank runs the ONE ranking over this daemon's accounts and what the boxes offer, and
// records it as this turn's placement: the ranking and the placement it records are one
// choice (PATCHES §117), made once the boxes have been heard.
func (c *crossPoolRanking) rank(scheduler selectacct.Scheduler, local []accounts.Account, state string) (crossPoolPlacement, error) {
	c.hear(func() bool {
		return slices.ContainsFunc(c.server.offers(scheduler, local, c.turn.turnPlacement().session()), accountOffer.room)
	})
	var placement crossPoolPlacement
	var places int
	err := c.turn.turnPlacement().choose(func(live map[string]int) (on placedAccount, err error) {
		placement, places, err = c.place(withLiveCounts(scheduler, live), local)
		return c.placedOn(placement), err
	})
	if err != nil {
		return placement, err
	}
	c.turn.turnPlacement().speaksFor(placement.winner(), placement.Why)
	c.server.logPlacement(c.turn.turnPlacement(), placement)
	c.ranked = true
	c.scheduler, c.local, c.placement = scheduler, local, placement
	c.candidates = len(local) + places
	if state != "" {
		c.sessionState = state
	}
	c.kept = ""
	return placement, nil
}

// placedOn is where a ranking's answer places the turn.
func (c *crossPoolRanking) placedOn(placement crossPoolPlacement) placedAccount {
	switch {
	case placement.Peer != nil:
		return peerPlacement(placement.Peer.Peer.name(), string(c.provider), placement.Peer.Account)
	case placement.HasLocal:
		return localPlacement(placement.Account)
	}
	return placedAccount{}
}

// recompute re-runs the last ranking with this turn's failures removed (P6).
func (c *crossPoolRanking) recompute() (crossPoolPlacement, error) {
	return c.rank(c.scheduler, c.local, "")
}

// forcedRerank is the ranking of a FORCED switch that local can serve (P8):
// next -- the best local replacement, which serves the turn if no peer account
// outranks it -- against what every box offers. Every forced re-rank
// site with a local replacement in hand calls it: the usage failover
// (forcedSwitchAcrossPools), a dead credential (the handler, after
// refreshSelectedAccount failed over) and the Opus substitution stage. next
// stays in every recompute after a refusal (P6).
func (c *crossPoolRanking) forcedRerank(scheduler selectacct.Scheduler, next accounts.Account) (crossPoolPlacement, error) {
	return c.rank(scheduler, []accounts.Account{next}, "forced")
}

// rankPeersOnly ranks what the boxes offer alone: local cannot serve.
func (c *crossPoolRanking) rankPeersOnly() (crossPoolPlacement, error) {
	return c.rank(selectacct.NewScheduler(nil).ForModel(c.poolModel), nil, "")
}

// placeForSession is where selection ranks. ranking nil is this daemon's own
// pool alone.
//
// Selection always needs a LOCAL account -- it is what serves the turn when no
// peer does, and what the session is pinned to meanwhile -- so an empty local
// pool is selection's ErrNoAccounts exactly as before, whatever the peers hold:
// the handler's no-account chain then ranks the peers alone (serveAcrossPeers).
//
// placement is the turn's placement in flight (PATCHES §117), which a ranking
// of this daemon's pool alone records into; a cross-pool ranking records into
// its turn's.
func (s Server) placeForSession(scheduler selectacct.Scheduler, local []accounts.Account, ranking *crossPoolRanking, placement *turnPlacement, state string) (crossPoolPlacement, error) {
	if len(local) == 0 {
		return crossPoolPlacement{}, selectacct.ErrNoAccounts
	}
	if ranking != nil {
		return ranking.rank(scheduler, local, state)
	}
	var placed crossPoolPlacement
	err := placement.choose(func(live map[string]int) (placedAccount, error) {
		var err error
		placed, err = placeHere(withLiveCounts(scheduler, live), local)
		return localPlacement(placed.Account), err
	})
	if err == nil {
		placement.speaksFor(placed.winner(), placed.Why)
		s.logPlacement(placement, placed)
	}
	return placed, err
}

// --- acting on the ranking ----------------------------------------------------

// crossPoolLocal describes the local side for the decision log.
type crossPoolLocal struct {
	Account  string
	Capacity routingCapacity
	// Cause is why local cannot serve this turn, when it cannot (the
	// transient refresh, the no-account chain): the decision line's
	// local_cause. Empty when local was ranked.
	Cause string
}

// serveCrossPoolDecision acts on the placement selection made for this turn:
// local wins -> false (serve locally); a peer wins -> its box takes the chat, and on
// a failed attempt the SAME ranking recomputes without it, until one takes it,
// local wins, or the bound is reached (then local).
func (s Server) serveCrossPoolDecision(w http.ResponseWriter, r *http.Request, agentType, sessionID string, local crossPoolLocal, ranking *crossPoolRanking) (handed bool) {
	clientGone := false
	defer func() {
		// Every peer attempt failed and selection's pick serves the turn: it
		// is a new session there after all.
		if !handed && !clientGone {
			s.noteDeferredLocalSession(ranking, agentType, sessionID)
		}
	}()
	if !ranking.ranked {
		s.logCrossPoolDecision(agentType, sessionID, local, ranking, crossPoolPlacement{Local: true}, cmp.Or(ranking.kept, crossPoolNotRanked), false)
		return false
	}
	placement := ranking.placement
	for recompute := ranking.turn.failedBefore(); ; recompute = true {
		if placement.Local || placement.Peer == nil {
			s.logCrossPoolDecision(agentType, sessionID, local, ranking, placement, crossPoolReason(placement, ranking), recompute)
			return false
		}
		if ranking.turn.boundReached() {
			s.logCrossPoolDecision(agentType, sessionID, local, ranking, crossPoolPlacement{Local: true, BestPeer: placement.Peer},
				"refusal bound reached ("+strconv.Itoa(remotePoolMaxTargetRefusals)+" failed peer attempts); serving locally", recompute)
			return false
		}
		s.logCrossPoolDecision(agentType, sessionID, local, ranking, placement, crossPoolReason(placement, ranking), recompute)
		out := s.attemptCandidate(r, agentType, sessionID, r.URL.Path, r.URL.RawQuery, *placement.Peer, ranking)
		if out.answer != nil {
			writeResponse(w, out.answer)
			return true
		}
		if out.left {
			clientGone = true
			return false
		}
		next, err := ranking.recompute()
		if err != nil {
			return false
		}
		placement = next
	}
}

// attemptCandidate has the box of a ranked candidate take the chat, and books a failure
// against the turn.
func (s Server) attemptCandidate(r *http.Request, agentType, sessionID, path, rawQuery string, candidate crossPoolCandidate, ranking *crossPoolRanking) handing {
	r = attemptOn(r, candidate)
	out := s.handTo(candidate.Peer, r, agentType, sessionID, path, rawQuery, candidate.Account)
	if out.answer == nil && !out.left {
		s.bookFailedAttempt(candidate.Peer, candidate.Account, out, ranking.turn, agentType, sessionID)
	}
	return out
}

// bookFailedAttempt records a failed attempt on the turn, and logs a refusal.
func (s Server) bookFailedAttempt(p *RemotePool, target string, out handing, turn *remotePoolTurn, agentType, sessionID string) {
	turn.forget(p)
	if out.silent && p.forFront().Back() != nil && time.Now().Before(turn.until) {
		return // it has fallen silent since it answered, and is waited for as before that
	}
	turn.recordFailure(p.name(), target, out)
	if s.Logger != nil && target != "" && out.why.Kind == switchForced {
		turn.mu.Lock()
		attempts := turn.attempts
		turn.mu.Unlock()
		s.Logger.Warn("remote pool target refused",
			"remote", p.name(), "agent", agentType, "session", sessionID,
			"target_account", target, "reason", out.why.Reason, "switch", out.why.Kind.String(),
			"continuing", out.continuing, "status", out.status, "attempts", attempts)
	}
}

// crossPoolReason says why the placement landed where it did, and, wherever a peer
// competed, what decided and over whom (F4).
func crossPoolReason(placement crossPoolPlacement, ranking *crossPoolRanking) string {
	decided := ""
	if placement.Clause != "" {
		decided = " (" + placement.Clause
		if placement.RunnerUp != "" {
			decided += "; runner-up " + placement.RunnerUp
		}
		decided += ")"
	}
	switch {
	case placement.Peer != nil:
		return "a peer account's budget comes before every local account's" + decided
	case !ranking.measured && ranking.considered > 0:
		return "no peer has answered"
	case !placement.HasLocal:
		return "no peer account is eligible"
	case placement.BestPeer == nil:
		return "no peer account is eligible; staying local"
	default:
		return "local still outranks every eligible peer account" + decided
	}
}

// crossPoolDecisionLevel is the level of a `remote pool decision` line. A turn
// selection KEPT on its account without ranking it -- warm, or a cold session
// its provider retains -- is Debug: nothing competed and nothing moved, the
// line only restates that, and it is written on every turn of every live
// session. In the laptop's last 10 hours before §39 those lines were 99% of the
// decision lines and 55% of subrouter.err.log's bytes (PATCHES §39). Every line
// a ranking produced stays Info: a peer won, local won against a peer (clause
// and runner-up say why), a recompute after a refusal, local unable to serve.
// So does a turn never ranked without a kept reason (crossPoolNotRanked): a
// ranking that failed and was invalidated, which nothing else logs.
func crossPoolDecisionLevel(ranking *crossPoolRanking, placement crossPoolPlacement, recompute bool) slog.Level {
	if ranking != nil && ranking.kept != "" && !ranking.rankedAlready() &&
		placement.Local && placement.Peer == nil && placement.BestPeer == nil && !recompute {
		return slog.LevelDebug
	}
	return slog.LevelInfo
}

// logCrossPoolDecision is the `remote pool decision` line (D6). Its peer_* keys describe
// the winning (or best) peer candidate, and the target_* ones the winner. boxes is what
// each box answered and how long it took, and waited how long the turn waited for them.
func (s Server) logCrossPoolDecision(agentType, sessionID string, local crossPoolLocal, ranking *crossPoolRanking, placement crossPoolPlacement, reason string, recompute bool) {
	if s.Logger == nil {
		return
	}
	if placement.Peer != nil {
		s.logMainModelRelease(ranking.turn, placement.Peer.Account, placement.Peer.Peer.name())
	} else {
		s.logMainModelRelease(ranking.turn, local.Account, "")
	}
	level := crossPoolDecisionLevel(ranking, placement, recompute)
	if !s.Logger.Enabled(context.Background(), level) {
		return
	}
	peer := placement.Peer
	if peer == nil {
		peer = placement.BestPeer
	}
	peerHeadroom := 0.0
	if peer != nil {
		peerHeadroom = peer.Offer.Room
	}
	targetPeer, targetAccount, targetReason := "", "", ""
	targetLive, targetPlaced := 0, 0
	if placement.Peer != nil {
		targetPeer, targetAccount = placement.Peer.Peer.name(), placement.Peer.Account
		targetReason = placement.Peer.Offer.Standing.String()
		targetLive, targetPlaced = placement.Peer.Offer.Sessions, placement.Peer.Placed
	}
	refusedPeer, refusedAccount, refusedReason := "", "", ""
	if recompute {
		ranking.turn.mu.Lock()
		refusedPeer, refusedAccount, refusedReason = ranking.turn.lastRefused.Peer, ranking.turn.lastRefused.Account, ranking.turn.lastReason
		ranking.turn.mu.Unlock()
	}
	var boxes []string
	for _, h := range ranking.turn.heard[ranking.model()] {
		boxes = append(boxes, h.String())
	}
	// Why a request did or did not leave for a peer is otherwise invisible,
	// and the answer turns on values computed three call frames away and one
	// network hop out.
	s.Logger.Log(context.Background(), level, "remote pool decision",
		"agent", agentType, "session", sessionID,
		"account", local.Account,
		"local_cause", local.Cause,
		"local_headroom", local.Capacity.Headroom,
		"local_known", local.Capacity.Known,
		"below_floor", local.Capacity.BelowFloor,
		"peer_headroom", peerHeadroom,
		"peer_known", peer != nil,
		"prefer_peer", placement.Peer != nil,
		"reason", reason,
		"clause", placement.Clause,
		"runner_up", placement.RunnerUp,
		"session_state", ranking.sessionState,
		"target_peer", targetPeer,
		"target_account", targetAccount,
		"target_reason", targetReason,
		"target_live_sessions", targetLive,
		"target_placed", targetPlaced,
		"candidates", ranking.candidates,
		"peers", ranking.considered,
		"waited", ranking.turn.waited.Round(time.Millisecond).String(),
		"boxes", strings.Join(boxes, ", "),
		"recompute", recompute,
		"refused_peer", refusedPeer,
		"refused_account", refusedAccount,
		"refused_reason", refusedReason)
}

// --- local cannot serve ---------------------------------------------------------

// serveAcrossPeers gives the chat of a turn LOCAL CANNOT SERVE to the best account that a
// box offers: the same ranking with no local candidate, the same refusal loop and bound.
// When none is offered the front asks the boxes itself, with the refusal of this one.
//
// A side request places nothing. Its front finds a box for it by itself, too.
//
// local is the cause, for the decision line.
func (s Server) serveAcrossPeers(w http.ResponseWriter, r *http.Request, provider accounts.Provider, poolModel, agentType, sessionID string, turn *remotePoolTurn, local crossPoolLocal) bool {
	return s.servePeersAlone(w, r, s.newCrossPoolRanking(r, provider, poolModel, turn), agentType, sessionID, local,
		"local cannot serve; best eligible peer account")
}

// serveFableAcrossPeers ranks what the boxes offer on the Fable pool for
// a Fable turn no local account can take as Fable, before §11 rewrites it to
// Opus (PATCHES §116): Fable becomes Opus only when none is left, so an account
// that has some and its number of sessions takes the turn as well.
func (s Server) serveFableAcrossPeers(w http.ResponseWriter, r *http.Request, agentType, sessionID string, turn *remotePoolTurn, local crossPoolLocal) bool {
	return s.servePeersAlone(w, r, s.newCrossPoolRanking(r, accounts.ProviderClaude, agentclaude.FableFeature, turn), agentType, sessionID, local,
		"local cannot serve on the Fable pool; best eligible peer account, before Opus")
}

// servePeersAlone is the refusal loop over a ranking of the peers alone.
func (s Server) servePeersAlone(w http.ResponseWriter, r *http.Request, ranking *crossPoolRanking, agentType, sessionID string, local crossPoolLocal, why string) bool {
	out := s.handAcrossPools(r, ranking, ranking.rankPeersOnly, nil, local, agentType, sessionID, r.URL.Path, r.URL.RawQuery, "no account of its machine could take it", why)
	if out == nil {
		return false
	}
	writeResponse(w, out)
	return true
}

// remotePoolStageAcrossPeers is serveAcrossPeers at the transport level: local failover
// burned through every account.
func (s Server) remotePoolStageAcrossPeers(r *http.Request, provider accounts.Provider, poolModel, agentType, sessionID, clientPath, rawQuery, reason string, turn *remotePoolTurn) (*http.Response, bool) {
	ranking := s.newCrossPoolRanking(r, provider, poolModel, turn)
	out := s.handAcrossPools(r, ranking, ranking.rankPeersOnly, nil, crossPoolLocal{}, agentType, sessionID, clientPath, rawQuery, leftBecause(reason), "local failover exhausted; best eligible peer account")
	return out, out != nil
}

// fableStageAcrossPeers is serveFableAcrossPeers at the transport level: local
// failover found no account that serves this Fable turn as Fable, so the
// boxes' accounts are ranked alone on the Fable pool before the Opus
// substitution (PATCHES §116).
func (s Server) fableStageAcrossPeers(r *http.Request, agentType, sessionID, clientPath, rawQuery, reason string, turn *remotePoolTurn) (*http.Response, bool) {
	return s.remotePoolStageAcrossPeers(r, accounts.ProviderClaude, agentclaude.FableFeature, agentType, sessionID, clientPath, rawQuery, reason, turn)
}

// forcedSwitchAcrossPools is owner rule P8 inside local failover: the account
// this turn was on was FORCED off it (a spent window, a dead credential), so
// where the turn goes is the ONE ranking over next -- local failover's
// candidate, scored by the turn's scheduler exactly as selection scores it
// (live debits, reserves) -- and what every box offers. next stays in every
// recompute after a refusal (P6: any "nope" recomputes overall), so a refused
// peer account hands the turn back to next rather than to a lower peer
// account. false means local failover continues on next.
func (s Server) forcedSwitchAcrossPools(r *http.Request, ranking *crossPoolRanking, scheduler selectacct.Scheduler, next accounts.Account, agentType, sessionID, clientPath, rawQuery, reason string) (*http.Response, bool) {
	if ranking == nil {
		return nil, false
	}
	first := func() (crossPoolPlacement, error) { return ranking.forcedRerank(scheduler, next) }
	// The decision line reports next exactly as selection measures it: the
	// scheduler is the one the ranking scored it on, so local_known says what
	// the ranking knew rather than a zero value's false.
	local := crossPoolLocal{Account: next.ID, Capacity: s.routingCapacityFor(s.scheduler(), scheduler, next)}
	out := s.handAcrossPools(r, ranking, first, &next, local, agentType, sessionID, clientPath, rawQuery, leftBecause(reason), "")
	return out, out != nil
}

func leftBecause(reason string) string {
	return cmp.Or(leftWords[reason], "the provider refused a turn there")
}

// handAcrossPools is the refusal loop of a turn that leaves its account, or has none here.
// first is the entry's ranking. next is local failover's candidate on a forced switch: it is
// in every recompute, and whenever it wins -- or no box offers anything, or the bound is
// reached -- the answer is nil and local failover serves the turn on it. why is for the
// decision line of a turn that has no next.
func (s Server) handAcrossPools(r *http.Request, ranking *crossPoolRanking, first func() (crossPoolPlacement, error), next *accounts.Account, local crossPoolLocal, agentType, sessionID, clientPath, rawQuery, left, why string) *http.Response {
	if !s.peerForwardingAllowed(r) {
		return nil
	}
	turn := ranking.turn
	turn.placement.leaves(left)
	placement, err := first()
	for recompute := turn.failedBefore(); ; recompute = true {
		if next != nil {
			why = crossPoolReason(placement, ranking)
		}
		if err != nil || placement.Peer == nil {
			// A forced switch that no peer outranks is local failover as before §31, and
			// is logged only once an attempt on a peer failed (D6).
			if next == nil {
				s.logCrossPoolDecision(agentType, sessionID, local, ranking, crossPoolPlacement{}, crossPoolReason(crossPoolPlacement{}, ranking), recompute)
			} else if recompute && err == nil {
				s.logCrossPoolDecision(agentType, sessionID, local, ranking, placement, why, recompute)
			}
			return nil
		}
		if turn.boundReached() {
			s.logCrossPoolDecision(agentType, sessionID, local, ranking, crossPoolPlacement{Local: next != nil, BestPeer: placement.Peer},
				"refusal bound reached ("+strconv.Itoa(remotePoolMaxTargetRefusals)+" failed peer attempts)", recompute)
			return nil
		}
		s.logCrossPoolDecision(agentType, sessionID, local, ranking, placement, why, recompute)
		out := s.attemptCandidate(r, agentType, sessionID, clientPath, rawQuery, *placement.Peer, ranking)
		if out.answer != nil || out.left {
			return out.answer
		}
		placement, err = ranking.recompute()
	}
}

// onceRemotePoolStage asks the boxes once per client request.
// replayablePostRetryTransport wraps usageLimitRetryTransport on the OUTSIDE, so
// a network error replays the whole RoundTrip on the same transport value; the
// Opus stage needs the same guard for the same reason.
func onceRemotePoolStage(stage func(reason string) (*http.Response, bool)) func(string) (*http.Response, bool) {
	var once sync.Once
	return func(reason string) (*http.Response, bool) {
		first := false
		once.Do(func() { first = true })
		if !first {
			return nil, false
		}
		return stage(reason)
	}
}

package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// A placement counts as live on its account from the moment it is chosen
// (PATCHES §117). Owner, 2026-11-29, approved counting a placement as live
// when it is chosen ("I say yes to burst fix").
//
// A session used to count as live only once its request was under way
// (ActiveSessions.Begin, after selection), so new sessions placed in the same
// instant all read an account under the number that it takes, and twenty at once
// all went to one that took four, on a daemon's own accounts and through a box.
//
// Now a turn that ranks holds one placement, on the account its last ranking
// chose, from that choice until the turn ends. A choice reads the live counts
// and records its placement in one step (turnPlacement.choose), so the next
// choice counts it:
//
//   - On this daemon's own accounts, a placement counts where it was chosen,
//     for the turn's whole life, and its session is not counted a second time
//     through its request under way (liveSessionCounts).
//   - A box judges a targeted turn and records its placement in the same step
//     (selectTargetedAccount), so it holds its accounts to their number
//     whatever its deciders believe.
//   - On a peer's account, a decider counts its own placements that the peer had not taken
//     yet when it was asked, on top of what it offered (placedSince). The peer names those
//     that it has counted, from the same look (inFlight): its word that it has them, and the
//     question itself, take as long as the line does, and a chat that counted twice
//     meanwhile would leave room unused on the account that loses its week first.
//
// A warm session's turn ranks nothing and holds no placement. It counts once
// its request is under way, as before.

// placedAccount is where a placement was chosen: one of this daemon's
// accounts (peer empty, key its ScoreKey) or a peer's (key provider NUL
// account, as the peer's verdicts are read). The zero value is nowhere.
type placedAccount struct {
	peer string
	key  string
}

func localPlacement(account accounts.Account) placedAccount {
	return placedAccount{key: selectacct.ScoreKey(schedulerAccountProvider(account.Provider), account.ID)}
}

func peerPlacement(peer, provider, account string) placedAccount {
	return placedAccount{peer: peer, key: provider + "\x00" + account}
}

// turnPlacement is one turn's placement in flight. The handler opens it once
// the turn's session is known and ends it when the turn ends; every ranking
// the turn makes records into it.
type turnPlacement struct {
	active *ActiveSessions
	store  *session.Store
	key    string // the session's scoped key
	// on and at are where the turn's last ranking placed it, and when. Under
	// active.mu, and meaningful while active.placed holds the turn.
	on placedAccount
	at time.Time
	// taken is from when on what the box that it is on says counts the session, zero while
	// that is not known.
	taken time.Time
	// done: the turn has ended, and its session was handed to the peer
	// (endTurn). Under active.mu.
	done bool
	// said goes into the session's record. Under active.mu.
	said said
}

// openPlacement is the placement of a turn of agentType's sessionID: nil with
// §117 off, or with no tracker or session store to count live sessions by,
// which makes every choice rank on the counts its scheduler carries and record
// nothing.
func (s Server) openPlacement(agentType, sessionID string) *turnPlacement {
	if s.ActiveSessions == nil || s.Sessions == nil || sessionID == "" {
		return nil
	}
	p, a := &turnPlacement{active: s.ActiveSessions, store: s.Sessions, key: session.ScopedSessionKey(agentType, sessionID)}, s.ActiveSessions
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.turns == nil {
		a.turns = map[*turnPlacement]bool{}
	}
	a.turns[p] = true
	return p
}

// agents is how many sessions of each provider have a turn under way.
func (a *ActiveSessions) agents() map[accounts.Provider]float64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	out, seen := map[accounts.Provider]float64{}, map[string]bool{}
	for turn := range a.turns {
		if agent, _, _ := strings.Cut(turn.key, ":"); !seen[turn.key] {
			seen[turn.key] = true
			out[providerForStoredSession(agent)]++
		}
	}
	return out
}

type turnPlacementKey struct{}

// withPlacement carries a turn's placement to the failover that has only the
// request's context (Server.goOnWith).
func withPlacement(ctx context.Context, p *turnPlacement) context.Context {
	return context.WithValue(ctx, turnPlacementKey{}, p)
}

// placementOf is the placement of the turn on ctx, or nil.
func placementOf(ctx context.Context) *turnPlacement {
	p, _ := ctx.Value(turnPlacementKey{}).(*turnPlacement)
	return p
}

// choose runs rank on the live counts as they stand, every other placement in
// flight included, and records its answer as the turn's placement before the
// next choice reads them. rank gets this daemon's live counts by ScoreKey and
// reads a peer's through the turn (remotePoolTurn.placedSince). The turn's own
// earlier placement is not counted: it is the one being chosen again. A rank
// that fails, or that places the turn where this daemon counts nothing (an
// untargeted forward), leaves the turn with no placement. On a nil placement
// rank gets nil and ranks on its scheduler's own counts.
func (p *turnPlacement) choose(rank func(live map[string]int) (placedAccount, error)) error {
	if p == nil {
		_, err := rank(nil)
		return err
	}
	a := p.active
	a.placing.Lock()
	defer a.placing.Unlock()
	a.setPlacement(p, placedAccount{})
	on, err := rank(liveSessionCounts(p.store, a, p.key))
	if err != nil {
		return err
	}
	a.setPlacement(p, on)
	return nil
}

// session is the key of the session that is placed, "" for a nil placement.
func (p *turnPlacement) session() string {
	if p == nil {
		return ""
	}
	return p.key
}

// ranked reports whether the turn was given its account anew, so that nothing of its
// chat is cached there yet.
func (p *turnPlacement) ranked() bool {
	if p == nil {
		return false
	}
	p.active.mu.Lock()
	defer p.active.mu.Unlock()
	return p.active.placed[p]
}

// servedLocally moves the turn's placement, when it has one, to the account
// of this daemon that an attempt is sent on (usageLimitRetryTransport): a turn
// its ranking sent to a peer is served here when the peer attempts end, a
// selected account whose credential is dead fails over to another, and a spent
// account fails over, or a request spills, inside the transport. A move is
// made under the choice lock, so no choice ranks on the counts from before it.
func (p *turnPlacement) servedLocally(account accounts.Account) {
	if p == nil {
		return
	}
	a, on := p.active, localPlacement(account)
	a.mu.Lock()
	stays := !a.placed[p] || p.on == on
	a.mu.Unlock()
	if stays {
		return
	}
	a.placing.Lock()
	defer a.placing.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.placed[p] {
		p.on = on
	}
}

// end ends the turn's placement. The handler defers it.
func (p *turnPlacement) end() {
	if p != nil {
		p.active.setPlacement(p, placedAccount{})
		p.active.mu.Lock()
		delete(p.active.turns, p)
		p.active.mu.Unlock()
	}
}

// endTurn is end for a turn on ctx. A session handed to the peer (PATCHES
// §153) goes on counting there, for as long as the peer counts it before its
// first turn: the handler is done with it at once, and another choice may have
// asked that peer a moment before it took the session.
func (p *turnPlacement) endTurn(ctx context.Context) {
	if turn := relayTurnOf(ctx); p != nil && turn != nil && turn.handedOver {
		p.endIn(placedAwaits)
		return
	}
	p.end()
}

func (p *turnPlacement) endIn(after time.Duration) {
	p.active.mu.Lock()
	p.done = true
	p.active.mu.Unlock()
	time.AfterFunc(after, p.end)
}

// lentOut counts the session on account for as long as another daemon may send its turns with the account's login.
func (p *turnPlacement) lentOut(account accounts.Account, lasts time.Duration) {
	if p == nil {
		return
	}
	p.active.placing.Lock()
	defer p.active.placing.Unlock()
	p.active.setPlacement(p, localPlacement(account))
	p.endIn(lasts)
}

// setPlacement places p on on, now, or ends its placement for the zero value.
func (a *ActiveSessions) setPlacement(p *turnPlacement, on placedAccount) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if on == (placedAccount{}) {
		delete(a.placed, p)
		return
	}
	for earlier := range a.placed {
		if earlier.key == p.key && earlier.done {
			delete(a.placed, earlier)
		}
	}
	if a.placed == nil {
		a.placed = map[*turnPlacement]bool{}
	}
	p.on, p.at, p.taken = on, time.Now(), time.Time{}
	a.placed[p] = true
}

// inFlight is the sessions that count as live on this daemon at one moment, by their keys.
type inFlight struct {
	// running have a request under way and are placed nowhere: each counts on the account in its record.
	running map[string]bool
	// placed is those placed on each of this daemon's accounts, by ScoreKey: once, however many
	// of a session's turns are placed there.
	placed map[string]map[string]bool
}

// inFlight looks once, under one lock. The session keyed except is left out.
func (a *ActiveSessions) inFlight(except string) inFlight {
	a.mu.Lock()
	defer a.mu.Unlock()
	live := inFlight{running: make(map[string]bool, len(a.counts)), placed: map[string]map[string]bool{}}
	for key, count := range a.counts {
		if count > 0 && key != except {
			live.running[key] = true
		}
	}
	for p := range a.placed {
		if p.key == except {
			continue
		}
		delete(live.running, p.key)
		if p.on.peer != "" {
			continue
		}
		if live.placed[p.on.key] == nil {
			live.placed[p.on.key] = map[string]bool{}
		}
		live.placed[p.on.key][p.key] = true
	}
	return live
}

// counts is how many there are on each account, by ScoreKey.
func (live inFlight) counts(store *session.Store) map[string]int {
	counts := countsByScoreKey(store.CountsOf(maps.Keys(live.running)))
	for account, sessions := range live.placed {
		counts[account] += len(sessions)
	}
	return counts
}

// names is who they are, as chatSum has them. Whoever sent one here may not have heard yet that it
// is counted, and must not count it on top (placedSince).
func (live inFlight) names() (sums []string) {
	for key := range live.running {
		sums = append(sums, chatSum(key))
	}
	for _, sessions := range live.placed {
		for key := range sessions {
			sums = append(sums, chatSum(key))
		}
	}
	return sums
}

// takenOver notes that the box counts the session now.
func (p *turnPlacement) takenOver() {
	if p != nil {
		p.active.mu.Lock()
		defer p.active.mu.Unlock()
		p.taken = time.Now()
	}
}

// chatSum stands for a session's key: who has sent the session knows it by that, and
// nobody else learns its name.
func chatSum(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

// placedSince is how many sessions this daemon has placed on on, in flight, that
// a peer asked at bodyAt may not have counted: it had not said yet that it has
// them, and does not name them among those it counted. A zero bodyAt counts none.
func (a *ActiveSessions) placedSince(on placedAccount, bodyAt time.Time, counted []string) int {
	if a == nil || bodyAt.IsZero() {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	sessions := map[string]bool{}
	for p := range a.placed {
		if p.on == on && (p.at.After(bodyAt) || p.taken.IsZero() || p.taken.After(bodyAt)) && !slices.Contains(counted, chatSum(p.key)) {
			sessions[p.key] = true
		}
	}
	return len(sessions)
}

// placedSince is ActiveSessions.placedSince on a peer's account, read through
// the turn: zero for a turn that holds no placement (§117 off, a side request).
func (t *remotePoolTurn) placedSince(peer, provider, account string, bodyAt time.Time, counted []string) int {
	if t == nil || t.placement == nil {
		return 0
	}
	return t.placement.active.placedSince(peerPlacement(peer, provider, account), bodyAt, counted)
}

// turnPlacement is the turn's placement; nil for a nil turn.
func (t *remotePoolTurn) turnPlacement() *turnPlacement {
	if t == nil {
		return nil
	}
	return t.placement
}

// liveSessionCounts is the scheduler's live concurrency by ScoreKey: every
// session with a request under way, on the account its store record names --
// unless it has a placement in flight, which counts it on the account it was
// chosen for instead, once. The session keyed except is left out (choose's
// own). Without a tracker it counts every assignment, as
// activeSessionCountsByAccount does.
func liveSessionCounts(store *session.Store, active *ActiveSessions, except string) map[string]int {
	if active == nil {
		return SchedulerSessionCounts(store)
	}
	if store == nil {
		return map[string]int{}
	}
	return active.inFlight(except).counts(store)
}

// withLiveCounts is scheduler ranking on live, or on its own counts for nil.
func withLiveCounts(scheduler selectacct.Scheduler, live map[string]int) selectacct.Scheduler {
	if live == nil {
		return scheduler
	}
	return scheduler.WithLiveSessionCounts(live)
}

package proxy

import (
	"errors"
	"net"
	"net/http"
	"sync"
	"time"
)

type webSocketTurnGate struct {
	lifecycle *Lifecycle
	mu        sync.Mutex
	// ends holds the admitted turns whose finishing event has
	// not been seen, oldest first; inFlight also counts a finished turn
	// until its release runs.
	ends          []webSocketTurn
	inFlight      int
	retired       bool
	firstTurnOwed bool
	lastUpstream  time.Time
	quiet         *time.Timer
	closed        bool
	closeIdle     func()
	// socket is the request that opened it, nil where nobody counts. Each turn on it counts for a new build's trial as a request does.
	socket *trafficRecord
	// how is what becomes of the turns that are under way when the socket has ended (endedBy).
	ended bool
	how   outcome
}

// webSocketTurn is a turn from when its client sends it until it has the end of the answer, however often the turn goes out meanwhile.
type webSocketTurn struct {
	release func()
	record  *trafficRecord
	begun   bool // its answer
}

func newWebSocketTurnGate(s Server, r *http.Request) webSocketTurnGate {
	socket := trafficRecordOf(r.Context())
	if socket != nil {
		socket.carried = true
	}
	return webSocketTurnGate{lifecycle: s.Lifecycle, socket: socket}
}

// retiredWebSocketQuiet is how long a retired socket's upstream must have
// been silent before the socket closes. The turn count pairs turns by event
// type, and a finishing-class event does not always end its turn: an "error"
// can come before the rest of the response, which a close at once would cut.
const retiredWebSocketQuiet = 2 * time.Second

func (g *webSocketTurnGate) closingLocked() bool {
	return g.retired && g.inFlight == 0 && !g.firstTurnOwed
}

func (g *webSocketTurnGate) admit() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closingLocked() {
		return false
	}
	endTurn, admitted := g.lifecycle.TryBeginWebSocketTurn()
	if !admitted {
		return false
	}
	g.firstTurnOwed = false
	g.inFlight++
	turn := webSocketTurn{release: func() {
		endTurn()
		g.mu.Lock()
		g.inFlight--
		g.mu.Unlock()
		g.closeIfIdle()
	}}
	if g.socket != nil {
		now := time.Now()
		turn.record = &trafficRecord{stats: g.socket.stats, caller: g.socket.caller, came: now,
			progress: &requestProgress{started: now, since: now, phase: phaseRouting}}
		g.socket.stats.turns.asked(turn.record)
	}
	g.ends = append(g.ends, turn)
	return true
}

// passesOn: what the client sent goes to the other side now, which each turn waits for from then on, whichever has it.
func (g *webSocketTurnGate) passesOn() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, turn := range g.ends {
		if turn.record != nil {
			turn.record.progress.after(phaseRouting, phaseProvider)
		}
	}
}

// endedBy says why the direction that reads the client, or the other side, ends. The first of the two has ended the socket. Without an
// error, or where the connection was closed here already, this daemon did it. Else the client has left, or the other side said no.
func (g *webSocketTurnGate) endedBy(client bool, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case g.ended:
		return
	case err == nil, errors.Is(err, net.ErrClosed):
		g.how = turnBroken
	case !client:
		g.how = turnElsewhere // its client brings it again, and there it counts anew
	}
	g.ended = true
}

func (g *webSocketTurnGate) noteUpstream() {
	g.mu.Lock()
	g.lastUpstream = time.Now()
	g.mu.Unlock()
}

// answered: the client has something of the answer to the oldest turn.
func (g *webSocketTurnGate) answered() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.ends) == 0 || g.ends[0].begun {
		return
	}
	g.ends[0].begun = true
	if record := g.ends[0].record; record != nil {
		record.stats.turns.becomes(record, turnServed)
	}
}

func (g *webSocketTurnGate) closeIfIdle() {
	g.mu.Lock()
	if g.closed || !g.closingLocked() {
		g.mu.Unlock()
		return
	}
	if wait := retiredWebSocketQuiet - time.Since(g.lastUpstream); wait > 0 {
		if g.quiet == nil {
			g.quiet = time.AfterFunc(wait, g.closeIfIdle)
		} else {
			g.quiet.Reset(wait)
		}
		g.mu.Unlock()
		return
	}
	g.closed = true
	g.mu.Unlock()
	g.closeIdle()
}

// finish dequeues the oldest turn, which ended so, and returns its release. The
// caller runs that once the finishing event has been delivered: a shutdown that
// saw the count fall before then could exit before the client had it.
func (g *webSocketTurnGate) finish(how outcome) func() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.ends) == 0 {
		return func() {}
	}
	turn := g.ends[0]
	g.ends = g.ends[1:]
	return func() { turn.ends(how) }
}

func (t webSocketTurn) ends(how outcome) {
	if t.record != nil {
		t.record.stats.turns.becomes(t.record, how) // where the end is all that came
		t.record.stats.turns.ends(t.record, how)
	}
	t.release()
}

// releaseAll ends every turn still counted, when the relay closes: a socket
// that dies mid-turn must not hold a shutdown open until its deadline.
func (g *webSocketTurnGate) releaseAll() {
	g.endedBy(false, nil) // if nobody has said why
	g.mu.Lock()
	ends, how := g.ends, g.how
	g.ends = nil
	g.mu.Unlock()
	for _, turn := range ends {
		turn.ends(how)
	}
}

// closeWhenRetired has closeIdle end the socket between two turns once this process
// retires. One that has retired before, or a socket for one turn, still serves the first.
func (g *webSocketTurnGate) closeWhenRetired(oneTurn bool, closeIdle func()) (stop func()) {
	g.closeIdle = closeIdle
	select {
	case <-g.lifecycle.Retired():
		oneTurn = true
	default:
	}
	g.mu.Lock()
	g.retired, g.firstTurnOwed = oneTurn, oneTurn
	g.mu.Unlock()
	done := make(chan struct{})
	go func() {
		select {
		case <-g.lifecycle.Retired():
		case <-done:
			return
		}
		g.mu.Lock()
		g.retired = true
		g.mu.Unlock()
		g.closeIfIdle()
	}()
	return func() {
		close(done)
		g.mu.Lock()
		g.closed = true
		if g.quiet != nil {
			g.quiet.Stop()
		}
		g.mu.Unlock()
	}
}

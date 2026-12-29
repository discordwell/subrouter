package proxy

import (
	"sync"
	"time"
)

type webSocketTurnGate struct {
	lifecycle *Lifecycle
	mu        sync.Mutex
	// ends holds the releases of admitted turns whose finishing event has
	// not been seen, oldest first; inFlight also counts a finished turn
	// until its release runs.
	ends          []func()
	inFlight      int
	retired       bool
	firstTurnOwed bool
	lastUpstream  time.Time
	quiet         *time.Timer
	closed        bool
	closeIdle     func()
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
	g.ends = append(g.ends, func() {
		endTurn()
		g.mu.Lock()
		g.inFlight--
		g.mu.Unlock()
		g.closeIfIdle()
	})
	return true
}

func (g *webSocketTurnGate) noteUpstream() {
	g.mu.Lock()
	g.lastUpstream = time.Now()
	g.mu.Unlock()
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

// finish dequeues the oldest turn's release. The caller runs it once the
// finishing event has been delivered: a shutdown that saw the count fall
// before then could exit before the client had it.
func (g *webSocketTurnGate) finish() func() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.ends) == 0 {
		return func() {}
	}
	end := g.ends[0]
	g.ends = g.ends[1:]
	return end
}

// releaseAll ends every turn still counted, when the relay closes: a socket
// that dies mid-turn must not hold a shutdown open until its deadline.
func (g *webSocketTurnGate) releaseAll() {
	g.mu.Lock()
	ends := g.ends
	g.ends = nil
	g.mu.Unlock()
	for _, end := range ends {
		end()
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

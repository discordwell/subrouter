package proxy

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discordwell/subrouter/internal/relay"
)

type Lifecycle struct {
	startedAt time.Time
	gateMu    sync.Mutex
	draining  atomic.Bool
	// stopping is set once, by Stop, and never cleared. Written under gateMu,
	// so every websocket turn either started before it (and is
	// counted) or is refused after it.
	stopping atomic.Bool
	active   atomic.Int64
	// shuttingDown is set once, by BeginShutdown at SIGTERM, and never
	// cleared: the drain socket keeps answering until the process exits, and a
	// resume there must not undo the drain of a process that is leaving.
	shuttingDown atomic.Bool
	// websocketTurns counts websocket turns in flight: a response.create
	// forwarded upstream whose finishing event the client has not yet been
	// sent. active cannot answer that question for a websocket, because the
	// handler that counts it runs for the socket's whole life, and a Codex
	// socket stays open, idle, between turns.
	websocketTurns atomic.Int64
	// background counts StartBackground work still running; backgroundIdle
	// is closed when it drops to zero. Both under gateMu.
	background     int
	backgroundIdle chan struct{}
	retired        chan struct{}
	requests       requestTable
	unused         unusedConnections
	// leaving is closed by whichever comes first, Retire or BeginShutdown.
	leaving chan struct{}
	leave   sync.Once
	// turns is what this process knows of the turns that fronts have sent it.
	turns  *relay.Numbers
	bodies *bodyBudget
}

func NewLifecycle() *Lifecycle {
	return &Lifecycle{startedAt: time.Now().UTC(), retired: make(chan struct{}), leaving: make(chan struct{}), requests: newRequestTable(), turns: relay.NewNumbers(), bodies: newBodyBudget()}
}

// Leaving is closed once the process has started to leave: retired by the
// supervisor, or told to stop.
func (l *Lifecycle) Leaving() <-chan struct{} {
	return l.leaving
}

// BeginProxyRequest counts a request as active until the function that it
// returns is called.
func (l *Lifecycle) BeginProxyRequest() func() {
	if l == nil {
		return func() {}
	}
	l.active.Add(1)
	return func() {
		l.active.Add(-1)
	}
}

func (l *Lifecycle) Drain() {
	if l != nil {
		// Under gateMu so that, once Drain returns, StartBackground can no
		// longer start anything WaitBackground would miss.
		l.gateMu.Lock()
		l.draining.Store(true)
		l.gateMu.Unlock()
	}
}

// StartBackground runs fn on its own goroutine as work graceful shutdown waits
// for (WaitBackground), unless the process is draining: then it starts nothing
// and reports false. http.Server.Shutdown waits only for handlers, so work a
// handler hands off outlives it untracked -- the stale-score sweep (PATCHES
// section 44) refreshes OAuth tokens, and a process that exits between the
// provider's rotation and the save keeps a spent refresh token. A nil
// Lifecycle runs fn untracked.
func (l *Lifecycle) StartBackground(fn func()) bool {
	if l == nil {
		go fn()
		return true
	}
	l.gateMu.Lock()
	if l.draining.Load() {
		l.gateMu.Unlock()
		return false
	}
	if l.background == 0 {
		l.backgroundIdle = make(chan struct{})
	}
	l.background++
	l.gateMu.Unlock()
	go func() {
		defer l.endBackground()
		fn()
	}()
	return true
}

func (l *Lifecycle) endBackground() {
	l.gateMu.Lock()
	defer l.gateMu.Unlock()
	l.background--
	if l.background == 0 {
		close(l.backgroundIdle)
		l.backgroundIdle = nil
	}
}

// WaitBackground waits until no StartBackground work is running or ctx ends,
// and reports whether it saw the work finish.
func (l *Lifecycle) WaitBackground(ctx context.Context) bool {
	if l == nil {
		return true
	}
	for {
		l.gateMu.Lock()
		idle := l.backgroundIdle
		l.gateMu.Unlock()
		if idle == nil {
			return true
		}
		select {
		case <-idle:
		case <-ctx.Done():
			return false
		}
	}
}

// Why a resume was refused.
var (
	// ErrResumeShuttingDown: no resume undoes the drain BeginShutdown made. The
	// process is leaving; the drain socket answers until it exits, and a resume
	// there would make drain-status call it ready and let StartBackground admit
	// work the exit may not wait for (PATCHES section 38.1).
	ErrResumeShuttingDown = errors.New("subrouter is shutting down; a resume would not keep it serving")
)

// Resume undoes a Drain. It refuses, with ErrResumeShuttingDown, once
// BeginShutdown has run. The check and the resume are one step under gateMu,
// and BeginShutdown sets its drain and its mark under the same lock, so no
// resume lands between the two.
func (l *Lifecycle) Resume() error {
	if l == nil {
		return nil
	}
	l.gateMu.Lock()
	defer l.gateMu.Unlock()
	if l.shuttingDown.Load() {
		return ErrResumeShuttingDown
	}
	l.draining.Store(false)
	return nil
}

// Stop is Drain for a process that is exiting: serve calls it on SIGTERM once
// its listeners have drained, just before it waits for the websocket turns in
// flight. On top of Drain it refuses every websocket turn not already in
// flight (TryBeginWebSocketTurn), so the relay closes the socket 1012 and the
// client replays the turn on the next process. That is what bounds the wait by
// the turns in flight when it began: a busy Codex socket would otherwise start
// turn after turn on a process waiting to exit. Resume does not undo it.
func (l *Lifecycle) Stop() {
	if l == nil {
		return
	}
	l.gateMu.Lock()
	l.draining.Store(true)
	l.stopping.Store(true)
	l.gateMu.Unlock()
}

// BeginShutdown is the Drain serve makes on SIGTERM. It also marks the
// process as leaving for good, which drain-status reports as shutting_down
// and which no resume undoes (Resume): the drain socket, unlike
// the listeners, answers until the process exits, so a deploy can watch the
// old process drain (PATCHES section 38.1). The drain and the mark are set in
// one step under gateMu. Set apart, a resume that took the gate between them
// cleared the drain of a process already marked as leaving.
func (l *Lifecycle) BeginShutdown() {
	if l == nil {
		return
	}
	l.gateMu.Lock()
	l.draining.Store(true)
	l.shuttingDown.Store(true)
	l.gateMu.Unlock()
	l.requests.leave()
	l.leaves()
}

func (l *Lifecycle) leaves() {
	l.leave.Do(func() {
		close(l.leaving)
		go l.bodies.leaves()
	})
}

func (l *Lifecycle) ShuttingDown() bool {
	return l != nil && l.shuttingDown.Load()
}

// Left open, an idle Codex websocket pins this generation until Codex closes
// it, which can be hours.
func (l *Lifecycle) Retire() {
	if l == nil {
		return
	}
	l.leaves()
	l.gateMu.Lock()
	defer l.gateMu.Unlock()
	select {
	case <-l.retired:
	default:
		close(l.retired)
	}
	l.requests.leave()
}

func (l *Lifecycle) Retired() <-chan struct{} {
	if l == nil {
		return nil
	}
	return l.retired
}

func (l *Lifecycle) replaced() bool {
	select {
	case <-l.Retired():
		return true
	default:
		return false
	}
}

// TryBeginWebSocketTurn admits one websocket turn, unless Stop has run.
func (l *Lifecycle) TryBeginWebSocketTurn() (func(), bool) {
	if l == nil {
		return func() {}, true
	}
	l.gateMu.Lock()
	defer l.gateMu.Unlock()
	if l.stopping.Load() {
		return func() {}, false
	}
	l.websocketTurns.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() { l.websocketTurns.Add(-1) })
	}, true
}

func (l *Lifecycle) ActiveWebSocketTurns() int64 {
	if l == nil {
		return 0
	}
	return l.websocketTurns.Load()
}

// lifecycleWaitPoll is how often WaitForWebSocketTurns rechecks the count.
const lifecycleWaitPoll = 50 * time.Millisecond

// WaitForWebSocketTurns blocks until no websocket turn is in flight, or ctx
// ends. After Stop the count can only fall, so a zero read is final. It exists
// for the part of a shutdown http.Server.Shutdown cannot see: a websocket is a
// hijacked connection, which Shutdown neither waits for nor closes.
func (l *Lifecycle) WaitForWebSocketTurns(ctx context.Context) error {
	ticker := time.NewTicker(lifecycleWaitPoll)
	defer ticker.Stop()
	for l.ActiveWebSocketTurns() > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return nil
}

func (l *Lifecycle) Draining() bool {
	return l != nil && l.draining.Load()
}

func (l *Lifecycle) ActiveProxyRequests() int64 {
	if l == nil {
		return 0
	}
	return l.active.Load()
}

func (l *Lifecycle) Status() map[string]any {
	if l == nil {
		return map[string]any{
			"draining":               false,
			"active_proxy_requests":  int64(0),
			"active_websocket_turns": int64(0),
			"shutting_down":          false,
		}
	}
	return map[string]any{
		"draining": l.Draining(),
		// Includes every open websocket, idle ones too, so on a daemon with
		// Codex clients it does not reach 0. active_websocket_turns is the part
		// of it a shutdown waits for.
		"active_proxy_requests":  l.ActiveProxyRequests(),
		"active_websocket_turns": l.ActiveWebSocketTurns(),
		"shutting_down":          l.ShuttingDown(),
		"started_at":             l.startedAt.Format(time.RFC3339),
	}
}

package relay

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// A turn has left for a box, and its connection falls silent. The box may be
// running it, or never have got it: on 2026-12-22 24 of 25 such turns had never
// arrived, and each cost its person three minutes. So a front numbers what it
// sends, and asks. Only a "no" of the box lets a turn go out again, and that
// binds the box: should the turn still arrive, it is not run.

const (
	// NumberHeader is the number of a turn, new each time that it is sent. It is
	// between a front and a box alone.
	NumberHeader = "X-Subrouter-Turn"
	// WorkerHeader on an answer names the process at the box's end of this
	// connection. Only that one can know which turns came over it.
	WorkerHeader = "X-Subrouter-Worker"
	// HasHeader asks whether the box has a turn, beside the question whether it is
	// there: "<worker> <number> <milliseconds since it was sent>". The answer has the
	// same name. An older box gives none.
	HasHeader = "X-Subrouter-Has"

	hasNot   = "no"      // it did not come whole, and will not run if it still does
	hasComes = "coming"  // the box is still getting it, for all it knows. A build from before 2026-12-29 says that it runs
	hasRuns  = "running" // the box has it
	hasEnded = "ended"   // the box has run it and written the answer
	hasDoubt = "unknown"

	hasNobody = "no answer" // the question did not get there, so it is asked again
)

const (
	// A box keeps a number for numberKept. The system of the machine that sent the
	// turn goes on trying to deliver it for one minute (silentAfter).
	numberKept = 10 * time.Minute
	numbersMax = 16384
	// numberMargin is for what a question and a turn need to cross.
	numberMargin = time.Minute
)

// Numbers is what one process of a box knows of the turns that came to it. When
// it may have forgotten one, it says so.
type Numbers struct {
	// Worker names this process. The name is made when a front first needs it: a
	// daemon that no front talks to does nothing that it didn't do before.
	Worker func() string

	mu     sync.Mutex
	max    int
	at     map[string]*number
	forgot time.Time // when the latest came that it knows no more
}

// number is one turn: its head came, then the parts of its body, and once that is
// whole it may run.
type number struct {
	came  time.Time
	part  time.Time // when the latest part of its body came, zero while the box has not begun to read it
	whole bool
	state string
	ended time.Time
}

func NewNumbers() *Numbers {
	return &Numbers{Worker: sync.OnceValue(rand.Text), max: numbersMax, at: map[string]*number{}}
}

// Come notes that the head of a turn is here. It is false for one that the box
// has said it does not have.
func (n *Numbers) Come(id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	now := time.Now()
	switch {
	case n.at[id] != nil:
		return false
	case n.room(now):
		n.at[id] = &number{came: now, state: hasRuns}
	default:
		n.forgot = now
	}
	return true
}

// Part notes that some of its body has come.
func (n *Numbers) Part(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if known := n.at[id]; known != nil {
		known.part = time.Now()
	}
}

// Begin notes that all of it has come, and says whether it may run: not when the
// box has said that it does not have it.
func (n *Numbers) Begin(id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	known := n.at[id]
	if known == nil {
		return true // there was no room for it, and so there is no "no" either
	}
	known.whole = true
	return known.state != hasNot
}

// End notes that the box is through with a turn. One that never came whole has
// not run.
func (n *Numbers) End(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	known := n.at[id]
	if known == nil || known.state != hasRuns {
		return
	}
	if known.state, known.ended = hasEnded, time.Now(); !known.whole {
		known.state = hasNot
	}
}

// Has answers a question (HasHeader).
func (n *Numbers) Has(question string) string {
	var worker, id string
	var ago int64
	if _, err := fmt.Sscanf(question, "%s %s %d", &worker, &id, &ago); err != nil || worker != n.Worker() || ago < 0 {
		return hasDoubt
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	now := time.Now()
	if known := n.at[id]; known != nil {
		if known.state == hasRuns && !known.whole {
			if known.part.IsZero() || now.Sub(known.part) < askAfter {
				return hasComes
			}
			known.state, known.ended = hasNot, now // the rest of it is lost
		}
		return known.state
	}
	sent := now.Add(-time.Duration(ago) * time.Millisecond)
	if now.Sub(sent) > numberKept-numberMargin || !sent.After(n.forgot.Add(numberMargin)) && !n.forgot.IsZero() || !n.room(now) {
		return hasDoubt
	}
	n.at[id] = &number{came: now, state: hasNot, ended: now}
	return hasNot
}

// room reports whether one more number can be kept. It forgets those that are
// old enough, and when that is not enough the oldest whose answer is written. A
// "no" is never forgotten early.
func (n *Numbers) room(now time.Time) bool {
	if len(n.at) < n.max {
		return true
	}
	var oldest string
	for id, known := range n.at {
		switch {
		case known.state == hasRuns:
		case now.Sub(known.ended) > numberKept:
			delete(n.at, id)
		case known.state == hasEnded && (oldest == "" || known.came.Before(n.at[oldest].came)):
			oldest = id
		}
	}
	if len(n.at) >= n.max && oldest != "" {
		if came := n.at[oldest].came; came.After(n.forgot) {
			n.forgot = came
		}
		delete(n.at, oldest)
	}
	return len(n.at) < n.max
}

// sending is a turn on its way to a box.
type sending struct {
	box    *Box
	number string
	conn   atomic.Pointer[boxConn]
	since  atomic.Int64 // when it got its connection, zero for not yet
	left   atomic.Bool  // some of what a box needs to run it has left
	heard  atomic.Bool  // the box has said which of its pieces it lacks
	older  atomic.Bool  // the box has asked for it without a word of them
}

// silentFor is how long nothing was heard on the turn's connection since it took
// it.
func (s *sending) silentFor() time.Duration {
	since := s.since.Load()
	if conn := s.conn.Load(); conn != nil {
		since = max(since, conn.heard.Load())
	}
	return time.Since(time.Unix(0, since))
}

// askAfter is how long a turn's connection says nothing until the front asks.
// The question has a connection of its own, and a turn asks one at a time, each
// after twice the pause of the one before: a box that is slow gets few more.
const askAfter = 5 * time.Second

// has asks the box what became of the turn.
func (s *sending) has(ctx context.Context) string {
	conn := s.conn.Load()
	if conn == nil || conn.worker.Load() == nil {
		return hasDoubt // a box of an older build, or a connection that never spoke
	}
	ago := time.Since(time.Unix(0, s.since.Load())).Milliseconds()
	header, err := s.box.question(ctx, s.box.fresh, fmt.Sprint(*conn.worker.Load(), " ", s.number, " ", ago))
	if err != nil {
		return hasNobody
	}
	switch answer := header.Get(HasHeader); answer {
	case hasNot, hasComes, hasRuns, hasEnded:
		return answer
	}
	return hasDoubt
}

// watched asks again and again while the turn's connection says nothing. It
// returns once the box has said that it does not have the turn, or has said
// twice that it has answered it, so that the answer is lost. "" means that ctx
// ended first.
func (s *sending) watched(ctx context.Context) string {
	ended, step := false, askAfter
	for silence := askAfter; ; {
		if s.since.Load() == 0 {
			if !pause(ctx, askAfter) {
				return ""
			}
			continue
		}
		if rest := silence - s.silentFor(); rest > 0 {
			if !pause(ctx, rest) {
				return ""
			}
			continue
		}
		switch s.has(ctx) {
		case hasNot:
			return hasNot
		case hasEnded:
			if ended {
				return hasEnded
			}
			ended, step = true, askAfter // it is written, and so has little time left to come
		}
		step = min(2*step, longestPause)
		silence = s.silentFor() + step
	}
}

// noteWorker remembers which process is at the other end of a connection.
func (c *boxConn) noteWorker(header http.Header) {
	if worker := header.Get(WorkerHeader); worker != "" && !strings.ContainsAny(worker, " \t") {
		c.worker.Store(&worker)
	}
}

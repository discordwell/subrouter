// The front is the one program that carries a turn to a box, on a laptop, on a
// box and on a rented machine alike, and that waits when a turn has to wait.
//
// It chooses no account. The box of a chat does, and says with a 421 where the
// chat goes instead. The front knows where each chat was last answered, whether
// a box is there, and what may be sent twice.
package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httputil"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/discordwell/subrouter/session"
)

const (
	// DefaultPatience is how long a box is silent before it counts as gone. The
	// owner, 2026-11-19: "at least 5 min b/c cache. probably longer".
	DefaultPatience = 15 * time.Minute
	// DefaultWait is under the 10 minutes that Claude Code gives a request.
	DefaultWait = 8 * time.Minute
	// DefaultRoom is how many turns may wait at once (PATCHES §58).
	DefaultRoom = 256

	longestPause = 30 * time.Second
	// A silent box is knocked at so often while a turn waits, and else a little
	// less.
	knockEvery = 5 * time.Second
	lookEvery  = 10 * time.Second
	// lookLast is how long a refused turn waits for one more look at a box that
	// was gone.
	lookLast = time.Second
	// proofEvery is how often this machine opens a new connection somewhere else
	// while a box is silent.
	proofEvery = 30 * time.Second
	saveEvery  = 5 * time.Second
)

// Front answers at the one address that a machine's agents know.
type Front struct {
	// Patience is how long a box must have been silent, while this machine was
	// online, until it is gone.
	Patience time.Duration
	// Moves: a chat whose box is gone is placed anew, on another box first and on
	// this machine last (the owner, 2026-11-19: "I'm like Switzerland"). Without
	// it the chat waits for its box, however long that is gone.
	Moves bool
	// Wait is how long one request waits. Its client sends it again after that.
	Wait time.Duration
	// Room is for the turns that wait. A turn for which there is none gets its
	// failure at once.
	Room *Room
	// Elsewhere opens a new connection to somewhere that is not a box. It is how
	// a machine that knows one box can tell that it is online itself.
	Elsewhere func(context.Context) error
	// Leaving is closed when another process has taken over. Whoever waits here
	// is sent there.
	Leaving <-chan struct{}
	// Draining says that this process takes no new work. A wait ends at its next
	// look.
	Draining func() bool
	// Socket carries an open WebSocket between a client and a box, and calls used
	// while its chat goes on. Without it the bytes are passed on as they are.
	Socket func(w http.ResponseWriter, in *http.Request, box string, conn *websocket.Conn, answer *http.Response, used func())
	// Stamp is what the client is to read in the head of another box's answer.
	Stamp func(in *http.Request, box string, header http.Header)

	boxes  func() []*Box
	logger *slog.Logger
	proxy  *httputil.ReverseProxy
	places places
	look   chan struct{} // a box has just failed
	warm   chan struct{} // a turn had to open a connection

	mu     sync.Mutex
	online stretch // in which new connections were opened
}

type stretch struct{ since, last time.Time }

// NewFront returns a front to boxes, this machine's own daemon first. The list may
// change, so it is asked for at each turn.
func NewFront(boxes func() []*Box, logger *slog.Logger) *Front {
	if logger == nil {
		logger = slog.Default()
	}
	f := &Front{Patience: DefaultPatience, Wait: DefaultWait, Room: &Room{Turns: DefaultRoom, Bytes: 512 << 20},
		boxes: boxes, logger: logger, look: make(chan struct{}, 1), warm: make(chan struct{}, 1)}
	f.proxy = &httputil.ReverseProxy{
		Rewrite:        func(*httputil.ProxyRequest) {},
		Transport:      carrier{f},
		FlushInterval:  -1,
		ModifyResponse: func(r *http.Response) error { return turnFrom(r.Request.Context()).receive(r) },
		ErrorHandler:   func(_ http.ResponseWriter, r *http.Request, err error) { turnFrom(r.Context()).failed(err) },
		ErrorLog:       slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
	return f
}

// Room is how many turns may wait at once, and how many bytes of theirs.
type Room struct {
	Turns int
	Bytes int64

	mu    sync.Mutex
	turns int
	bytes int64
}

func (r *Room) has(size int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.turns < r.Turns && r.bytes+size <= r.Bytes
}

func (r *Room) take(size int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.turns >= r.Turns || r.bytes+size > r.Bytes {
		return false
	}
	r.turns, r.bytes = r.turns+1, r.bytes+size
	return true
}

func (r *Room) leave(size int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.turns, r.bytes = r.turns-1, r.bytes-size
}

// Waiting is how many turns wait now.
func (r *Room) Waiting() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.turns
}

// ServeHTTP is a front that runs alone, on a machine without accounts.
func (f *Front) ServeHTTP(w http.ResponseWriter, in *http.Request) {
	switch {
	case in.URL.Path == "/_subrouter/health":
		f.health(w)
		return
	case strings.HasPrefix(in.URL.Path, "/_subrouter/"):
		http.Error(w, "this is a relay; ask a box", http.StatusNotFound)
		return
	}
	var whole bytes.Buffer
	if in.ContentLength > 0 && in.ContentLength <= bodyMax {
		whole.Grow(int(in.ContentLength) + bytes.MinRead)
	}
	if _, err := whole.ReadFrom(io.LimitReader(in.Body, bodyMax+1)); err != nil {
		http.Error(w, "the request body was cut", http.StatusBadRequest)
		return
	}
	if whole.Len() > bodyMax {
		http.Error(w, "the request body is too large", http.StatusRequestEntityTooLarge)
		return
	}
	in.Body, in.ContentLength = http.NoBody, 0
	f.Carry(w, in, f.boxes(), session.NewBody(whole.Bytes()))
}

// Carry brings one turn to the box of its chat, and its answer back. boxes are
// those that this client may use, this machine's own daemon first, and body is
// the whole of the turn's.
func (f *Front) Carry(w http.ResponseWriter, in *http.Request, boxes []*Box, body *session.Body) {
	t := f.newTurn(in, boxes, body)
	if len(boxes) == 0 {
		f.refuse(w, http.StatusServiceUnavailable, "no box is configured")
		return
	}
	in = in.WithContext(context.WithValue(in.Context(), turnKey{}, t))
	defer func() {
		t.stopWaiting(in, "client_gone")
		if t.out.kind == answered && !t.side {
			f.places.touch(t.key, t.box.Name) // its cache lasts from the end of the answer
		}
	}()
	for {
		over := !time.Now().Before(t.ends)
		box := f.next(t)
		if box == nil {
			if over {
				t.stopWaiting(in, "deadline")
				f.refuse(w, http.StatusServiceUnavailable, "no box can be reached. Retry shortly.")
				return
			}
			if f.lookOnceMore(in.Context(), t) {
				continue
			}
			if !f.wait(w, in, t) {
				return
			}
			continue
		}
		f.attempt(w, in, t, box, over)
		if t.out.kind == answered {
			t.stopWaiting(in, "answered")
			return
		}
		if in.Context().Err() != nil {
			return
		}
		switch t.out.kind {
		case elsewhere:
			if t.moves++; t.out.to == nil || t.moves > movesPerTurn {
				f.refuse(w, http.StatusBadGateway, "the boxes do not agree on where this session goes")
				return
			}
			f.logger.Info("session goes to another box", "session", t.key.id(), "from", box.Name, "to", t.out.to.Name, "lives_there", !t.out.placed)
			if t.named, t.askedBy = nil, nil; t.out.placed {
				t.named, t.askedBy = t.out.to, box
			} else {
				t.home, t.settled, t.evicted = t.out.to, true, false
				delete(t.said, t.home)
			}
			continue
		case broke:
			t.stopWaiting(in, "failed")
			f.logger.Warn("a box failed during a turn", "box", box.Name, "session", t.key.id(), "path", in.URL.Path, "error", t.out.err)
			f.refuse(w, http.StatusBadGateway, "the box failed during this turn. Retry.")
			return
		}
		f.logger.Warn("a box did not take a turn", "box", box.Name, "session", t.key.id(), "path", in.URL.Path, "why", t.out.kind.String(), "error", t.out.err)
		if over || t.once {
			t.stopWaiting(in, "deadline")
			f.refuse(w, http.StatusServiceUnavailable, "no box can take this turn now. Retry shortly.")
			return
		}
		t.said[box] = t.out.kind
		switch {
		case box == t.named:
			// It was only given a place there. Whoever gave it gives another.
			delete(t.said, t.askedBy)
			t.named, t.askedBy, t.strayed = nil, nil, true
		case box == t.home && t.out.kind == notOurs:
			f.refuse(w, http.StatusBadGateway, "box "+box.Name+", which has this session, does not show the certificate it is known by")
			return
		case box == t.home && (t.out.kind == noRoom || t.loose):
			t.evicted = true
		}
		if t.out.kind == noRoom || t.out.kind == notHeld {
			t.refusedBy = box
		}
	}
}

// next is the box to try now, or nil when the turn has to wait.
func (f *Front) next(t *turn) *Box {
	if t.named != nil {
		return t.named
	}
	if t.home != nil && !t.evicted {
		if t.said[t.home] == unasked && !t.home.failing() {
			return t.home
		}
		if !t.loose && (t.key.pin != "" || !f.Moves || !f.gone(t.home)) {
			return nil
		}
	}
	box, _ := f.others(t)
	return box
}

// others is the first box but its home that the turn may go to. more: one that
// may have room for it could not be asked, so the refusal of the rest is not the
// last word. A chat that lost its box comes to this machine only when every other
// box is gone too, or has no room.
func (f *Front) others(t *turn) (first *Box, more bool) {
	var here *Box
	for _, box := range t.boxes {
		switch said := t.said[box]; {
		case box == t.home, said == noRoom, said == notHeld, said == notOurs:
		case said != unasked, box.failing():
			more = more || box.Here != nil || !f.gone(box)
		case box.Here != nil && t.home != nil && !t.evicted:
			here = box
		case first == nil:
			first = box
		}
	}
	if first == nil && !more {
		first = here
	}
	return first, more
}

// lastWord: when box refuses the turn, nobody else can be asked.
func (f *Front) lastWord(t *turn, box *Box) bool {
	if box == t.named || t.home != nil && box != t.home && !t.evicted {
		return false // whoever sent it there is asked again, and a lost chat waits
	}
	before, evicted := t.said[box], t.evicted
	defer func() { t.said[box], t.evicted = before, evicted }()
	t.said[box], t.evicted = noRoom, t.home != nil
	first, more := f.others(t)
	return first == nil && !more && (t.looked || len(f.lost(t)) == 0)
}

// lost is the boxes that are gone. A turn does not wait for one of them.
func (f *Front) lost(t *turn) []*Box {
	return slices.DeleteFunc(slices.Clone(t.boxes), func(b *Box) bool { return !b.failing() || !f.gone(b) })
}

// lookOnceMore: every box that is there has refused the turn. One that was gone
// may have come back since the last knock. If it has not, whoever refused last
// is asked again, and that is the answer.
func (f *Front) lookOnceMore(ctx context.Context, t *turn) bool {
	lost := f.lost(t)
	if _, more := f.others(t); t.looked || more || t.refusedBy == nil || len(lost) == 0 || t.home != nil && !t.evicted {
		return false
	}
	t.looked = true
	ctx, cancel := context.WithTimeout(ctx, lookLast)
	defer cancel()
	var looking sync.WaitGroup
	for _, box := range lost {
		looking.Go(func() { _ = box.knock(ctx) })
	}
	looking.Wait()
	if delete(t.said, t.refusedBy); t.refusedBy == t.home {
		t.evicted = false
	}
	return true
}

// canWait: the turn may be kept, and there is room for it.
func (f *Front) canWait(t *turn) bool {
	return !t.socket && !t.once && (t.waiting() || f.Room.has(t.body.Size()))
}

// wait keeps the turn until a box that it needs is back, or for a while. It
// reports false once the client has its answer or has left.
func (f *Front) wait(w http.ResponseWriter, in *http.Request, t *turn) bool {
	if f.Draining != nil && f.Draining() {
		t.stopWaiting(in, "draining")
		f.refuse(w, http.StatusBadGateway, "subrouter is draining. Retry.")
		return false
	}
	if !f.canWait(t) || !t.waiting() && !f.Room.take(t.body.Size()) {
		f.refuse(w, http.StatusServiceUnavailable, "no box can take this turn now. Retry shortly.")
		return false
	}
	if !t.waiting() {
		t.since, t.pause = time.Now(), time.Second
		t.leaveRoom = func() { f.Room.leave(t.body.Size()) }
		f.logger.Warn("proxy hold started", "reason", t.why(), "agent", t.key.agent, "session", t.key.id(),
			"method", in.Method, "path", in.URL.Path, "waiting", f.Room.Waiting())
	}
	t.packed = nil
	poke(f.look)
	ctx, stop := context.WithCancel(in.Context())
	defer stop()
	enough := time.NewTimer(max(min(t.pause/2+rand.N(t.pause/2), time.Until(t.ends)), 0))
	defer enough.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-f.Leaving:
		t.stopWaiting(in, "leaving")
		f.refuse(w, http.StatusBadGateway, "subrouter is restarting. Retry.")
		return false
	case <-f.backAgain(ctx, t):
		// Not at once each time: a box may answer a knock and no turn.
		if !pause(ctx, min(time.Duration(t.tries)*100*time.Millisecond, knockEvery)) {
			return false
		}
	case <-enough.C:
	}
	t.tries++
	t.pause = min(2*t.pause, longestPause)
	t.named, t.askedBy, t.evicted, t.moves = nil, nil, false, 0
	for box, said := range t.said {
		if said != notHeld {
			delete(t.said, box)
		}
	}
	return true
}

// backAgain is closed when a box that the turn waits for answers again: its own,
// or for a chat without one any.
func (f *Front) backAgain(ctx context.Context, t *turn) <-chan struct{} {
	var awaited []<-chan struct{}
	for _, box := range t.boxes {
		if t.home != nil && box != t.home {
			continue
		}
		back := box.awaited()
		if said := t.said[box]; back == nil && (said == unsent || said == unasked) {
			back = closed // it came back meanwhile
		}
		if back != nil {
			awaited = append(awaited, back)
		}
	}
	switch len(awaited) {
	case 0:
		return nil
	case 1:
		return awaited[0]
	}
	any := make(chan struct{})
	var once sync.Once
	for _, back := range awaited {
		go func() {
			select {
			case <-back:
				once.Do(func() { close(any) })
			case <-ctx.Done():
			}
		}()
	}
	return any
}

var closed = func() <-chan struct{} { c := make(chan struct{}); close(c); return c }()

// gone: the box was silent for the patience, and this machine was online all
// that time. A machine that slept, had no network, or sat behind a gateway that
// refused new connections learned nothing about any box (PATCHES §67.1).
func (f *Front) gone(box *Box) bool {
	since, last := box.silence()
	if since.IsZero() {
		return false
	}
	online := f.provenOnline()
	if online.last.Before(last) {
		last = online.last
	}
	return last.Sub(latest(since, online.since)) >= f.Patience && time.Since(last) < unwatched
}

// refuse answers a turn that no box answered, as a server error that Claude Code
// and Codex try again.
func (f *Front) refuse(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", "5")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": "api_error", "message": "subrouter: " + message}})
}

func (f *Front) health(w http.ResponseWriter) {
	type state struct {
		Box string `json:"box"`
		Up  bool   `json:"up"`
	}
	var boxes []state
	up := false
	for _, box := range f.boxes() {
		s := state{box.Name, !box.failing()}
		boxes, up = append(boxes, s), up || s.Up
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": up, "relay": true, "boxes": boxes, "sessions": f.places.count(), "waiting": f.Room.Waiting()})
}

func far(boxes []*Box) []*Box {
	return slices.DeleteFunc(slices.Clone(boxes), func(b *Box) bool { return b.Here != nil })
}

// Run keeps connections to each box open until ctx ends, so that a turn starts
// with no handshake. It is also the one place that looks for a box that is
// silent. The turns wait for what it finds and do not dial themselves: a gateway
// that refuses connections because there are too many gets no more of them.
func (f *Front) Run(ctx context.Context) {
	warmDue := time.Now()
	for silent := 0; ; { // rounds in which a box was silent
		began, boxes := time.Now(), far(f.boxes())
		warm := !time.Now().Before(warmDue)
		if warm {
			warmDue = time.Now().Add(warmEvery)
		}
		failing := f.round(ctx, boxes, warm)
		if silent++; !failing {
			silent = 0
		}
		wait := time.Until(warmDue)
		switch {
		case failing && f.Room.Waiting() > 0:
			wait = min(wait, knockEvery)
		case failing:
			wait = min(wait, lookEvery)
		}
		select {
		case <-ctx.Done():
			return
		case <-f.look:
			// Whoever waits asks for a look each time, and a silent box gets one
			// knock in a while all the same. Only the first ones come fast: an idle
			// tailnet link drops its first packet (PATCHES §16).
			rest := knockEvery
			if silent < 3 {
				rest = time.Second
			}
			if failing && !pause(ctx, time.Until(began.Add(rest))) {
				return
			}
		case <-f.warm:
			if soon := time.Now().Add(rewarmAfter); soon.Before(warmDue) {
				warmDue = soon
			}
		case <-time.After(wait):
		}
	}
}

func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func poke(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// round looks at every box once. While one of them is silent, a new connection
// to another, or else elsewhere, shows that this machine is online.
func (f *Front) round(ctx context.Context, boxes []*Box, warm bool) (failing bool) {
	// A proof has to be from the time of the silence, not old, and there once the
	// patience has passed.
	online, now := f.provenOnline(), time.Now()
	wanted := now.Add(-proofEvery)
	for _, box := range boxes {
		if !box.failing() {
			continue
		}
		failing = true
		since, _ := box.silence()
		wanted = latest(wanted, since)
		if over := latest(since, online.since).Add(f.Patience); !since.IsZero() && over.Before(now) {
			wanted = latest(wanted, over)
		}
	}
	proof := func(box *Box) time.Time { return time.Unix(0, box.connected.Load()) }
	var asking sync.WaitGroup
	for _, box := range boxes {
		switch {
		case box.failing(), failing && proof(box).Before(wanted):
			asking.Go(func() { _ = box.knock(ctx) })
		case warm:
			for range warmConnections {
				asking.Go(func() {
					if began := time.Now(); box.ask(ctx, box.transport, 2*dialTimeout) == nil {
						box.answered()
					} else if ctx.Err() == nil && time.Unix(0, box.word.Load()).Before(began) {
						_ = box.knock(ctx)
					}
				})
			}
		}
	}
	asking.Wait()
	if failing {
		var last time.Time
		for _, box := range boxes {
			last = latest(last, proof(box))
		}
		if last.Before(wanted) && online.last.Before(wanted) && f.Elsewhere != nil && ctx.Err() == nil && f.Elsewhere(ctx) == nil {
			last = time.Now().Round(0)
		}
		f.proven(last)
	}
	return slices.ContainsFunc(boxes, (*Box).failing)
}

func (f *Front) provenOnline() stretch {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.online
}

func latest(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// proven: at that time this machine opened a new connection.
func (f *Front) proven(at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !at.After(f.online.last) {
		return
	}
	if at.Sub(f.online.last) > unwatched {
		f.online.since = at
	}
	f.online.last = at
}

// Keep holds the places in the files at path and beside it: it reads what was
// there, and goes on writing until ctx ends, and saved. A front that is leaving still
// places chats, and the next one has to know where (PATCHES §153.1).
func (f *Front) Keep(ctx context.Context, path string) (saved <-chan struct{}) {
	if err := f.places.load(path); err != nil {
		f.logger.Warn("the places of some sessions could not be read", "path", path, "error", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				f.Save(path)
				return
			case <-time.After(saveEvery):
				f.Save(path)
			}
		}
	}()
	return done
}

// Save writes the places now.
func (f *Front) Save(path string) {
	var names []string
	for _, box := range far(f.boxes()) {
		names = append(names, box.Name)
	}
	if err := f.places.save(path, names); err != nil {
		f.logger.Warn("the places of some sessions could not be saved", "path", path, "error", err)
	}
}

// Place is where a chat was last answered, as the daemon's lists show it.
type Place struct {
	Box, Account string
	Used         time.Time
}

// Places is each warm chat by its key in the daemon's tables.
func (f *Front) Places() map[string]Place {
	f.places.mu.Lock()
	defer f.places.mu.Unlock()
	out := map[string]Place{}
	for key, at := range f.places.at {
		if at.warm() && key.pin == "" {
			out[key.Key()] = Place{at.box, at.account, at.used}
		}
	}
	return out
}

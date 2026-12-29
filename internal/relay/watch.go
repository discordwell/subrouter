package relay

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Whether a box is there. Only a look says so, both ways. A turn that did not get
// through asks for a look and believes it. A box that a look did not find is
// silent. From then on no turn is sent to it, and one goroutine looks for it
// until it answers.

const (
	// warmConnections are kept open to each box, so a turn starts with no
	// handshake: two round trips.
	warmConnections = 4
	warmEvery       = 4 * time.Minute
	rewarmAfter     = 5 * time.Second

	// A box that said nothing for quietAfter is looked for before a chat goes to it
	// that does not live there (attempt).
	quietAfter = 5 * time.Second
	// askAnew is when a look that has no answer yet asks over a new connection too:
	// a dial that finds the tailnet silent has gone on to the public address by then.
	askAnew = nearTimeout + 500*time.Millisecond
	// lookEvery is the longest pause between two looks for a silent box.
	lookEvery = 5 * time.Second
	// countEvery is how often a look for a silent box is counted against it.
	countEvery = 30 * time.Second
	// unwatched is the longest gap between two counted looks that belong
	// together. After a longer one this machine slept, or was offline.
	unwatched = 2 * time.Minute
)

// silence lasts from the looks that did not find a box to the one that does.
type silence struct {
	over context.Context // ends with the silence
	end  context.CancelFunc
	err  error // what the latest look met
}

// look finds out whether the box is there, and is its failure or nil. Whoever
// wants to know meanwhile shares the look. It runs on its own clock, so a client
// that leaves ends its own wait alone.
func (f *Front) look(ctx context.Context, b *Box) error {
	b.mu.Lock()
	done := b.looking
	if done == nil {
		done = make(chan struct{})
		b.looking = done
		go func() {
			f.found(b, b.answers(f.life))
			close(done)
		}()
	}
	b.mu.Unlock()
	select {
	case <-done:
		_, err := b.silent()
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// answers asks the box twice before it says no: over an open connection if there
// is one, and over a new one as soon as the first question has failed or been
// silent for askAnew. An idle tailnet link drops its first packet (PATCHES
// §16), and open connections can all have died. The first question goes on beside
// the second: a gateway that refuses new connections can let open ones pass
// (2026-11-19), and to give one up closes it.
func (b *Box) answers(ctx context.Context) (failure error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type answer struct {
		anew bool
		err  error
	}
	said := make(chan answer, 2)
	ask := func(over http.RoundTripper, anew bool) { said <- answer{anew, b.ask(ctx, over)} }
	go ask(b.transport, false)
	late := time.After(askAnew)
	for asked, failed := 1, 0; failed < 2; {
		select {
		case <-late:
		case a := <-said:
			if a.err == nil {
				if a.anew && failed == 0 {
					b.transport.CloseIdleConnections() // they are as silent as the one that was asked
				}
				return nil
			}
			failure = a.err
			failed++
		}
		if asked == 1 {
			asked = 2
			go ask(b.fresh, true)
		}
	}
	return failure
}

// found notes what a look found, and is the only one that does.
func (f *Front) found(b *Box, err error) {
	b.mu.Lock()
	was, met := b.silence, b.counted
	b.looking = nil
	switch {
	case err == nil:
		b.silence, b.counted = nil, Silence{}
	case was != nil:
		was.err = err
	case f.life.Err() == nil:
		over, end := context.WithCancel(f.life)
		b.silence = &silence{over: over, end: end, err: err}
		if heard := b.lastWord(); b.counted.Began.IsZero() || heard.After(b.counted.Began) { // else it was silent before an update
			b.counted = Silence{Heard: heard, Began: time.Now().Round(0)}
		}
		go f.watch(b, over)
	}
	b.mu.Unlock()
	switch {
	case err == nil && was != nil:
		was.end()
		f.wantConnections()
		f.logger.Info("a box is back", "box", b.Name, "silent_for", time.Since(met.Began).Round(time.Second).String())
	case err != nil && was == nil:
		f.logger.Info("a box is silent, trying again", "box", b.Name, "error", err)
	}
}

// silent is why the box is silent and what ends with that, or nil for a box that
// is there.
func (b *Box) silent() (over context.Context, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.silence == nil {
		return nil, nil
	}
	return b.silence.over, b.silence.err
}

// quiet: nothing was heard of the box lately.
func (b *Box) quiet() bool {
	return time.Since(time.Unix(0, b.heard.Load())) > quietAfter
}

// watch looks for a silent box until it answers. A gateway that refuses
// connections because there are too many gets one more in a while and not one
// for each turn that waits.
func (f *Front) watch(b *Box, over context.Context) {
	var proved time.Time
	said := false
	for wait := time.Second; ; wait = min(2*wait, lookEvery) {
		if time.Since(proved) >= countEvery {
			if proved = time.Now(); f.online(b) {
				b.count()
			}
		}
		if s := b.Silence(); !said && slices.Contains([]State{Down, Gone}, s.State(time.Now())) {
			said = true
			_, err := b.silent()
			f.logger.Warn("a box does not answer", "box", b.Name, "since", s.Since, "error", err)
		}
		if !pause(over, wait) || f.look(over, b) == nil {
			return
		}
	}
}

// online opens a new connection to another box, or else elsewhere. Only that
// tells the silence of b from an outage of this machine: an open connection can
// pass where new ones are refused.
func (f *Front) online(b *Box) bool {
	for _, other := range far(f.boxes()) {
		if _, err := other.silent(); other == b || err != nil {
			continue
		}
		if other.ask(f.life, other.fresh) == nil {
			return true
		}
		go func() { _ = f.look(f.life, other) }() // so that its own silence is counted from now on
	}
	return f.Elsewhere != nil && f.Elsewhere(f.life) == nil
}

// count holds the latest look against the box. A machine that slept, had no network,
// or sat behind a gateway that refused new connections learned nothing about any box
// (PATCHES §67.1). The time is the wall clock's, since a Mac's other one stops while
// it sleeps (PATCHES §54).
func (b *Box) count() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.silence == nil || ownFailure(b.silence.err) {
		return
	}
	now := time.Now().Round(0)
	if now.Sub(b.counted.Last) > unwatched || time.Unix(0, b.heard.Load()).After(b.counted.Last) {
		b.counted.Since = now
	}
	b.counted.Last = now
}

// Silence is the box's, zero while it answers.
func (b *Box) Silence() Silence {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.silence == nil {
		return Silence{}
	}
	return b.counted
}

// Heard: the box has said something in this process.
func (b *Box) Heard() bool { return b.heard.Load() != 0 }

// Doubt has the front look for a box of which somebody else had no answer.
func (f *Front) Doubt(b *Box) {
	go func() { _ = f.look(f.life, b) }()
}

// lastWord is when the box last said anything, zero for never in this process.
func (b *Box) lastWord() time.Time {
	if at := b.heard.Load(); at != 0 {
		return time.Unix(0, at)
	}
	return time.Time{}
}

// Run keeps connections to each box open until the front ends, so that a turn
// starts with no handshake. A box to which nobody sends a turn is found silent
// here.
func (f *Front) Run() {
	for {
		var asking sync.WaitGroup
		for _, b := range far(f.boxes()) {
			if _, err := b.silent(); err != nil {
				continue
			}
			// One answer is enough. Behind a gateway that refuses new connections those
			// that find no open one fail, and a look then finds the open one in use: each
			// box was silent for a second of every six (2026-12-29).
			var each sync.WaitGroup
			var there atomic.Bool
			for range warmConnections {
				each.Go(func() {
					if b.ask(f.life, b.transport) == nil {
						there.Store(true)
					}
				})
			}
			asking.Go(func() {
				if each.Wait(); !there.Load() {
					_ = f.look(f.life, b)
				}
			})
		}
		asking.Wait()
		select {
		case <-f.life.Done():
			return
		case <-f.cold:
			if !pause(f.life, rewarmAfter) {
				return
			}
		case <-time.After(warmEvery):
		}
	}
}

// wantConnections has Run open some more soon: a turn had to open its own.
func (f *Front) wantConnections() {
	select {
	case f.cold <- struct{}{}:
	default:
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

func far(boxes []*Box) []*Box {
	return slices.DeleteFunc(slices.Clone(boxes), func(b *Box) bool { return b.Here != nil })
}

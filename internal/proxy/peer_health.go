package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Asking a quiet peer first (PATCHES §122, §132). A peer can be a box that stops itself when idle, and a stopped box's URL
// may take the connection at its provider's edge and never answer. A forward sent there waits out the header timeout and is
// never sent to that peer again (mayRunPeers). So before a turn goes to it, a peer that has been quiet must answer
// GET /_subrouter/health (checkAwake). A check that it took and did not answer finds it down: the turn goes on without it
// and is not held for it, and turns skip it without a check for peerSkipFor. A check whose request never left (a refused or
// failed dial) finds nothing down and is a failed dial, as before.
const (
	// peerProbeAfterQuiet: a peer that has not answered a turn or a health
	// check within this, or has failed since, is checked before a turn goes
	// to it. A busy peer is never checked; one quiet for longer costs one
	// round trip on its next turn. A usage read does not count: a box that
	// stops when idle stops while this daemon reads its usage, never while
	// it is serving turns.
	peerProbeAfterQuiet = 10 * time.Second
	// peerProbeTimeout bounds the check, as remotePoolAdminTimeout bounds
	// any other control read: a daemon that is up answers health at once.
	peerProbeTimeout = 3 * time.Second
	// peerSkipFor is how long turns skip a peer after a check found it down, before the next turn checks it again: the
	// breaker's cooldown, so a stopped peer costs one check per cooldown.
	peerSkipFor = remotePoolCooldown
)

// peerHealth is the state of one peer's health checks.
type peerHealth struct {
	// probeTimeout bounds a check; zero is peerProbeTimeout. A test shrinks it.
	probeTimeout time.Duration

	mu        sync.Mutex
	probe     *peerProbe // the health check in flight, nil when none
	checkedAt time.Time  // when the peer last answered a health check
	// downAt is when a check whose request reached the peer last got no
	// answer in time, or an answer but a 200.
	downAt time.Time
}

// peerProbe is one health check, shared by every turn that waits for it.
type peerProbe struct {
	done chan struct{}
	err  error
}

// peerSkipped is a turn's check answered without asking the peer: a check
// found it down within peerSkipFor.
type peerSkipped struct{ ago time.Duration }

func (e peerSkipped) Error() string {
	return fmt.Sprintf("a health check found the peer down %s ago", e.ago.Round(time.Second))
}

// checkAwake returns nil when a turn may go to the peer: it answered within
// peerProbeAfterQuiet with nothing failed since, or it answers a health check
// now. Concurrent turns share one check, which runs on its own clock, so a
// client that leaves ends only its own wait. A check the peer answers calls
// back, so the turns held for a peer retry at once (PATCHES §126). A peer
// that a check found down within peerSkipFor is not asked again: the answer
// is peerSkipped (PATCHES §132).
func (p *RemotePool) checkAwake(ctx context.Context, back func(peer string)) error {
	now := time.Now()
	if p.answeredRecently(now) {
		return nil
	}
	h := &p.health
	h.mu.Lock()
	if down := h.downAt; p.downAtCheckLocked() && now.Sub(down) < peerSkipFor {
		h.mu.Unlock()
		return peerSkipped{ago: now.Sub(down)}
	}
	probe := h.probe
	if probe == nil {
		probe = &peerProbe{done: make(chan struct{})}
		h.probe = probe
		go func() {
			probe.err = p.probeHealth()
			if probe.err == nil && back != nil {
				back(p.name())
			}
			h.mu.Lock()
			h.probe = nil
			h.mu.Unlock()
			close(probe.done)
		}()
	}
	h.mu.Unlock()
	select {
	case <-probe.done:
		return probe.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// answeredRecently reports the peer answering a turn or a health check within
// peerProbeAfterQuiet of now, with no counted failure after it.
func (p *RemotePool) answeredRecently(now time.Time) bool {
	p.breaker.mu.Lock()
	answered, failed := p.breaker.lastSuccessAt, p.breaker.lastFailureAt
	p.breaker.mu.Unlock()
	p.health.mu.Lock()
	if p.health.checkedAt.After(answered) {
		answered = p.health.checkedAt
	}
	p.health.mu.Unlock()
	return !answered.IsZero() && now.Sub(answered) <= peerProbeAfterQuiet && !failed.After(answered)
}

// downAtCheck reports a peer whose last health check found it down, and that
// has answered nothing since: a turn neither waits for it nor is held for it
// (PATCHES §132).
func (p *RemotePool) downAtCheck() bool {
	p.health.mu.Lock()
	defer p.health.mu.Unlock()
	return p.downAtCheckLocked()
}

// downAtCheckLocked is downAtCheck's reading of the checks and the breaker, with
// p.health.mu held.
func (p *RemotePool) downAtCheckLocked() bool {
	down := p.health.downAt
	if down.IsZero() || !down.After(p.health.checkedAt) {
		return false
	}
	p.breaker.mu.Lock()
	defer p.breaker.mu.Unlock()
	return down.After(p.breaker.lastSuccessAt)
}

// probeHealth asks the peer's daemon for /_subrouter/health, which needs no
// credential, and returns nil only for its 200: an edge that answers for a
// stopped box with an error page is not the daemon answering. A check whose
// request reached the peer and got no answer in time, or another answer,
// finds the peer down. One whose request never left (a failed lookup or
// dial, no route, a TLS handshake) finds nothing: that can be this machine's
// network, and the breaker's rules judge it as they judge a failed dial
// (PATCHES §54, §58).
func (p *RemotePool) probeHealth() error {
	sent, err := p.askHealth()
	now := time.Now()
	p.health.mu.Lock()
	defer p.health.mu.Unlock()
	switch {
	case err == nil:
		p.health.checkedAt = now
	case sent:
		p.health.downAt = now
	}
	return err
}

// askHealth is one check, and whether its request was written to the peer.
func (p *RemotePool) askHealth() (sent bool, err error) {
	timeout := p.health.probeTimeout
	if timeout <= 0 {
		timeout = peerProbeTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var wrote atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) { wrote.Store(info.Err == nil) },
	})
	target := *p.URL
	target.Path = strings.TrimSuffix(target.Path, "/") + "/_subrouter/health"
	target.RawQuery = ""
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return false, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return wrote.Load(), fmt.Errorf("health check: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode != http.StatusOK {
		return true, fmt.Errorf("health check answered %s", resp.Status)
	}
	p.breaker.noteAnswer(time.Now())
	return true, nil
}

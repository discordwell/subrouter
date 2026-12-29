package proxy

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/config"
)

// peers is each box of config.json that turns may go to, in its order.
func (s Server) peers() []*RemotePool {
	if s.PeerSet == nil {
		return nil
	}
	return s.PeerSet.Peers()
}

// peerForwardingAllowed is about the REQUEST, not about any one peer: no broker or lease mode, not
// already forwarded by another daemon, not a control-plane call.
func (s Server) peerForwardingAllowed(r *http.Request) bool {
	if len(s.peers()) == 0 {
		return false
	}
	// Team/broker mode leases a short-lived credential to THIS machine and
	// bypasses the local store entirely; the peer has its own broker identity
	// and cannot honour a lease it never issued. Same reason the transport
	// install guard excludes both.
	if s.CredentialBroker != nil || s.RequireSessionLease {
		return false
	}
	// A request that already came from another daemon must never be forwarded
	// again. Two daemons pointed at each other would otherwise recurse; with N
	// peers a request that arrived from any of them is served here or refused,
	// never re-forwarded (P7).
	if remotePoolInboundHop(r) >= 1 {
		return false
	}
	// A request naming a target account is a peer's targeted forward: it is
	// served on that account or refused, and never re-forwarded, even with no
	// hop header (PATCHES §31, D3).
	if r != nil && strings.TrimSpace(r.Header.Get(remotePoolTargetAccountHeader)) != "" {
		return false
	}
	// Control-plane calls ask who the CALLER is. Answering one from the peer
	// reports the PEER's organization and its entitlements -- which the client
	// then caches as its own identity.
	// Capacity is irrelevant here: these are tiny, and being answered by the
	// wrong account is not a degraded answer, it is a wrong one.
	if r != nil && controlPlanePath(r.URL.Path) {
		return false
	}
	return true
}

// peerHold reports where a session is held, if anywhere: the first live hold
// in configuration order. A session is held on at most one peer (claim and set
// clear it on the others), so the order only matters for a hold loaded from
// disk that a later claim has not yet superseded.
func (s Server) peerHold(key string) (*RemotePool, remotePoolDelegation, bool) {
	if key == "" {
		return nil, remotePoolDelegation{}, false
	}
	now := time.Now()
	for _, p := range s.peers() {
		if hold, ok := p.delegations.lookup(key, now); ok {
			return p, hold, true
		}
	}
	return nil, remotePoolDelegation{}, false
}

// peerHolds is each chat of this machine that lives on another box, by session key.
func (s Server) peerHolds() map[string]remotePoolDelegation {
	out := map[string]remotePoolDelegation{}
	if s.Front == nil {
		return out
	}
	for key, at := range s.Front.Places() {
		out[key] = remotePoolDelegation{Until: at.Used.Add(PeerHoldIdleTTL), Account: at.Account, Peer: at.Box, AnsweredAt: at.Used}
	}
	return out
}

// clearHoldElsewhere keeps one owner per session: a claim or hold on keep
// clears the key on every other peer.
func (s Server) clearHoldElsewhere(key string, keep *RemotePool) {
	for _, p := range s.peers() {
		if p != keep {
			p.delegations.clear(key)
		}
	}
}

// --- usage pages of the boxes ---------------------------------------------

// usageForDecision returns the cached usage body, starting ONE background
// fetch when it is older than remotePoolAdminTTL (or absent) and waiting at
// most until deadline for it. A zero deadline never waits.
func (p *RemotePool) usageForDecision(deadline time.Time) AdminSnapshot {
	path := remotePoolUsagePath
	p.admin.mu.Lock()
	cached, ok := p.admin.entries[path]
	if ok && cached.err == "" && time.Since(cached.at) < remotePoolAdminTTL {
		p.admin.mu.Unlock()
		return AdminSnapshot{Body: cached.body, At: cached.at, Reachable: true}
	}
	if ok && cached.err != "" && time.Since(cached.tried) < remotePoolAdminTTL {
		// A fetch failed moments ago: the last good body (or none) stands until
		// the TTL has passed, so an unreachable peer costs one fetch per TTL,
		// not the decision budget on every request.
		p.admin.mu.Unlock()
		return AdminSnapshot{Body: cached.body, At: cached.at, Reachable: false, Err: cached.err, Failing: cached.failing}
	}
	if p.admin.inflight == nil {
		p.admin.inflight = map[string]chan struct{}{}
	}
	done, running := p.admin.inflight[path]
	if !running {
		done = make(chan struct{})
		p.admin.inflight[path] = done
		go func() {
			// Its own context: the result outlives the request that started it.
			ctx, cancel := context.WithTimeout(context.Background(), remotePoolBackgroundReadTimeout)
			defer cancel()
			body, err := p.adminFetch(ctx, path)
			p.admin.store(path, body, err)
			p.admin.mu.Lock()
			delete(p.admin.inflight, path)
			p.admin.mu.Unlock()
			close(done)
		}()
	}
	p.admin.mu.Unlock()
	if wait := time.Until(deadline); wait > 0 {
		timer := time.NewTimer(wait)
		select {
		case <-done:
		case <-timer.C:
		}
		timer.Stop()
	}
	return p.cachedUsage()
}

// cachedUsage is the last good usage body with no fetch at all.
func (p *RemotePool) cachedUsage() AdminSnapshot {
	p.admin.mu.Lock()
	defer p.admin.mu.Unlock()
	cached, ok := p.admin.entries[remotePoolUsagePath]
	if !ok {
		return AdminSnapshot{}
	}
	return AdminSnapshot{Body: cached.body, At: cached.at, Reachable: cached.err == "", Err: cached.err, Failing: cached.failing}
}

// BoxesForTurns is the boxes that a turn may go to. One without a token for turns takes commands alone.
func BoxesForTurns(settings config.Settings) (boxes []config.Box) {
	for _, box := range settings.Boxes {
		if box.Token != "" {
			boxes = append(boxes, box)
		}
	}
	return boxes
}

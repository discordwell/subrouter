package proxy

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/config"
)

// N peers (PATCHES §31, D0; owner rule P7): a deciding daemon ranks its own
// accounts and the accounts of EVERY peer it is configured to use -- "the best
// across everything you can see". Each peer keeps its own client, dialer,
// breaker, admin cache and hold table, so one slow or dead peer costs
// only its own candidates.
//

// peers is every configured peer in configuration order: the boxes of
// config.json (PeerSet, re-read while serving, PATCHES §125). RemotePeers and
// RemotePool are for tests.
func (s Server) peers() []*RemotePool {
	if s.PeerSet != nil {
		return s.PeerSet.Peers()
	}
	if len(s.RemotePeers) > 0 {
		out := make([]*RemotePool, 0, len(s.RemotePeers))
		for _, p := range s.RemotePeers {
			if p != nil && p.URL != nil {
				out = append(out, p)
			}
		}
		return out
	}
	if s.RemotePool != nil && s.RemotePool.URL != nil {
		return []*RemotePool{s.RemotePool}
	}
	return nil
}

// firstPeer is the peer the single-peer entry points (and their tests) address.
func (s Server) firstPeer() *RemotePool {
	if peers := s.peers(); len(peers) > 0 {
		return peers[0]
	}
	return nil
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

// peerUsable is about ONE peer: configured, allowed for this caller, breaker closed.
func (s Server) peerUsable(p *RemotePool, r *http.Request) bool {
	return s.peerOpenTo(p, r) && p.breaker.allow(time.Now())
}

// peerOpenTo is peerUsable without the breaker: configured and allowed for
// this caller.
func (s Server) peerOpenTo(p *RemotePool, r *http.Request) bool {
	if p == nil || p.URL == nil {
		return false
	}
	// This daemon's own front goes to a box itself, or could not get there.
	if turn := relayTurnOf(r.Context()); turn != nil && turn.here && p.forFront() != nil && !turn.reaches[p.Fingerprint] {
		return false
	}
	// Whose accounts get spent is a policy question, not a capacity one.
	return p.allows(clientRemoteIP(r))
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

// peerHolds is every live hold by session key, each answered as peerHold
// answers it: the first peer in configuration order holding the key.
func (s Server) peerHolds() map[string]remotePoolDelegation {
	now := time.Now()
	out := map[string]remotePoolDelegation{}
	if s.Front != nil {
		for key, at := range s.Front.Places() {
			out[key] = remotePoolDelegation{Until: at.Used.Add(remotePoolDelegationTTLFor("")), Account: at.Account, Peer: at.Box, AnsweredAt: at.Used}
		}
		return out
	}
	for _, p := range s.peers() {
		for key, hold := range p.delegations.live(now) {
			if _, seen := out[key]; !seen {
				out[key] = hold
			}
		}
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

// WithName names the peer for logs, holds and X-Subrouter-Peer.
func (p *RemotePool) WithName(name string) *RemotePool {
	if p == nil {
		return nil
	}
	p.Name = strings.TrimSpace(name)
	return p
}

// --- decision-time usage reads -------------------------------------------

// remotePoolDecisionFetchBudget is the most a routing decision waits for peer
// usage fetches that were not already cached. Fetches run in parallel and in
// the background, so one slow or blackholed peer costs at most this once per
// remotePoolAdminTTL and never delays the others; a peer not back in time
// contributes its last good body (stale but real) or, with none, nothing.
const remotePoolDecisionFetchBudget = 250 * time.Millisecond

// remotePoolHoldVerdictMaxAge bounds how old a cached usage body may be before
// a held turn stops trusting its verdict on the hold's account (D5). Older
// than this and the held turn is simply forwarded: the peer judges it.
const remotePoolHoldVerdictMaxAge = 60 * time.Second

// usageForDecision returns the cached usage body, starting ONE background
// fetch when it is older than remotePoolAdminTTL (or absent) and waiting at
// most until deadline for it. A zero deadline never waits.
func (p *RemotePool) usageForDecision(deadline time.Time) AdminSnapshot {
	if p == nil || p.URL == nil {
		return AdminSnapshot{Err: "no peer configured"}
	}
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
	if p == nil {
		return AdminSnapshot{}
	}
	p.admin.mu.Lock()
	defer p.admin.mu.Unlock()
	cached, ok := p.admin.entries[remotePoolUsagePath]
	if !ok {
		return AdminSnapshot{}
	}
	return AdminSnapshot{Body: cached.body, At: cached.at, Reachable: cached.err == "", Err: cached.err, Failing: cached.failing}
}

// --- per-peer target marks -------------------------------------------------

// remotePoolTargetMarks is which of one peer's accounts refused a targeted turn
// since its last usage body: a fresh verdict supersedes a refusal.
type remotePoolTargetMarks struct {
	mu sync.Mutex
	// refused: (provider, account) -> the usage body time the refusal was
	// judged against, so a body measured after it lifts the mark.
	refused map[string]time.Time
}

func targetMarkKey(provider, account string) string {
	return provider + "\x00" + account
}

// markRefused records that account refused a targeted turn, until a usage
// body newer than bodyAt.
func (p *RemotePool) markRefused(provider, account string, bodyAt time.Time) {
	if p == nil || account == "" {
		return
	}
	p.targets.mu.Lock()
	defer p.targets.mu.Unlock()
	if p.targets.refused == nil {
		p.targets.refused = map[string]time.Time{}
	}
	p.targets.refused[targetMarkKey(provider, account)] = bodyAt
}

// refusedFor reports whether account's refusal still stands against a body
// measured at bodyAt.
func (p *RemotePool) refusedFor(provider, account string, bodyAt time.Time) bool {
	if p == nil {
		return false
	}
	p.targets.mu.Lock()
	defer p.targets.mu.Unlock()
	at, ok := p.targets.refused[targetMarkKey(provider, account)]
	if !ok {
		return false
	}
	if bodyAt.After(at) {
		delete(p.targets.refused, targetMarkKey(provider, account))
		return false
	}
	return true
}

// --- the boxes of config.json ---------------------------------------------

// BoxesForTurns is the boxes that a turn may go to. One without a token for turns takes commands alone.
func BoxesForTurns(settings config.Settings) (boxes []config.Box) {
	for _, box := range settings.Boxes {
		if box.Token != "" {
			boxes = append(boxes, box)
		}
	}
	return boxes
}

// poolOf is the link to a box for turns: near first while this machine is on the tailnet, then its address.
func poolOf(box config.Box) *RemotePool {
	p := NewRemotePool(box.Address, string(box.Token), "").WithFingerprint(box.Pin).WithName(box.Name)
	p.SharesClients = box.SharesClients
	if near, err := netip.ParseAddrPort(net.JoinHostPort(box.Near, peerPort(p.URL))); err == nil {
		p.dialTailnetFirst(near, thisHost.onTailnet)
	}
	return p
}

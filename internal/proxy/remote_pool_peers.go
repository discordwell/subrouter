package proxy

import (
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
		out[key] = remotePoolDelegation{Until: at.Used.Add(warmSessionIdleTTL()), Account: at.Account, Peer: at.Box, AnsweredAt: at.Used}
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

// BoxesForTurns is the boxes that a turn may go to. One without a token for turns takes commands alone.
func BoxesForTurns(settings config.Settings) (boxes []config.Box) {
	for _, box := range settings.Boxes {
		if box.SSH = ""; box.Token != "" { // that is for sr update, and a change of it makes no other box (PeerSet)
			boxes = append(boxes, box)
		}
	}
	return boxes
}

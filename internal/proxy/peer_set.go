package proxy

import (
	"log/slog"
	"slices"
	"sync"

	"github.com/discordwell/subrouter/internal/config"
)

// PeerSet is the boxes of config.json that turns may go to, as serve hands them over at its start and after each change: a
// daemon that serves somebody's chats takes up what changes there without a restart. A box whose record stays keeps its
// connections, its holds and its page.
type PeerSet struct {
	mu    sync.Mutex
	peers []*RemotePool
}

// Peers is the boxes as they stand.
func (ps *PeerSet) Peers() []*RemotePool {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.peers
}

// Take goes on with the boxes of settings.
func (ps *PeerSet) Take(settings config.Settings) {
	if ps == nil {
		return
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	var peers []*RemotePool
	for _, box := range BoxesForTurns(settings) {
		if i := slices.IndexFunc(ps.peers, func(p *RemotePool) bool { return p.Box == box }); i >= 0 {
			peers = append(peers, ps.peers[i])
		} else if p, err := poolOf(box); err == nil {
			peers = append(peers, p)
		} else { // config.go takes no such address
			slog.Warn("no turn goes to a box of config.json", "box", box.Name, "error", err)
		}
	}
	ps.peers = peers
}

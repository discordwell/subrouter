package proxy

import (
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/config"
)

// PeerSet is the boxes of config.json that turns may go to. A daemon that serves somebody's
// chats takes up what changes there without a restart: it looks once a second at most. A box
// whose record stays keeps its connections, its holds and its page. A file that cannot be read
// leaves the boxes as they were (config.Now), and the log says why.
type PeerSet struct {
	cfg   PeerSetConfig
	mu    sync.Mutex
	next  time.Time // of the next look
	peers []*RemotePool
	said  string // what the last look found wrong with the file
}

// PeerSetConfig is what serve gives a PeerSet.
type PeerSetConfig struct {
	// StateDir has config.json.
	StateDir string
	Logger   *slog.Logger
}

const peerSetCheckEvery = time.Second

// NewPeerSet reads the file once. What is wrong with it then serve says itself.
func NewPeerSet(cfg PeerSetConfig) *PeerSet {
	ps := &PeerSet{cfg: cfg, next: time.Now().Add(peerSetCheckEvery)}
	var problems []string
	var broken error
	ps.peers, problems, broken = ps.read()
	ps.said = wrongWith(problems, broken)
	return ps
}

// Peers is the boxes as they stand.
func (ps *PeerSet) Peers() []*RemotePool {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	now := time.Now()
	if now.Before(ps.next) {
		return ps.peers
	}
	ps.next = now.Add(peerSetCheckEvery)
	peers, problems, broken := ps.read()
	if said := wrongWith(problems, broken); said != ps.said {
		ps.said = said
		if broken != nil {
			ps.cfg.Logger.Warn("config.json cannot be used; the boxes stay as they were", "error", broken)
		} else {
			for _, problem := range problems {
				ps.cfg.Logger.Warn("config.json: " + problem)
			}
		}
	}
	ps.take(peers)
	return ps.peers
}

// read is the boxes of the file, those of an unchanged record as they are.
func (ps *PeerSet) read() (peers []*RemotePool, problems []string, broken error) {
	settings, problems, broken, _ := config.Now(ps.cfg.StateDir) // serve does not start where nothing can be read
	for _, box := range BoxesForTurns(settings) {
		if i := slices.IndexFunc(ps.peers, func(p *RemotePool) bool { return p.Box == box }); i >= 0 {
			peers = append(peers, ps.peers[i])
		} else if p, err := poolOf(box); err == nil {
			peers = append(peers, p)
		} else { // config.go takes no such address
			problems = append(slices.Clone(problems), "boxes."+box.Name+": "+err.Error())
		}
	}
	return peers, problems, broken
}

func wrongWith(problems []string, broken error) string {
	if broken != nil {
		return broken.Error()
	}
	return strings.Join(problems, "\n")
}

// take goes on with these boxes, and says which are new, gone or changed.
func (ps *PeerSet) take(peers []*RemotePool) {
	names := func(of, notIn []*RemotePool) (names []string) {
		for _, p := range of {
			if !slices.ContainsFunc(notIn, func(o *RemotePool) bool { return strings.EqualFold(o.Name, p.Name) }) {
				names = append(names, p.Name)
			}
		}
		return names
	}
	var changed []string
	for _, p := range peers {
		if !slices.Contains(ps.peers, p) {
			changed = append(changed, p.Name)
		}
	}
	added, removed := names(peers, ps.peers), names(ps.peers, peers)
	changed = slices.DeleteFunc(changed, func(name string) bool { return slices.Contains(added, name) })
	ps.peers = peers
	if len(added)+len(removed)+len(changed) > 0 {
		ps.cfg.Logger.Info("the boxes changed", "boxes", len(peers), "added", strings.Join(added, ","),
			"removed", strings.Join(removed, ","), "changed", strings.Join(changed, ","))
	}
}

package proxy

import (
	"context"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discordwell/subrouter/internal/config"
)

// The boxes of config.json, re-read while serving (PATCHES §125). A daemon
// serving a person's live sessions must never be restarted to add or remove a
// box. At most once a second, a read of the peer list stats the file, and a
// changed one (another file, size or modification time, the
// access-tokens.json rule) is read again:
//
//   - A box whose record is unchanged keeps its RemotePool, and with it its
//     breaker, holds and usage cache.
//   - A new or changed record is a new RemotePool, whose holds are persisted
//     from then on.
//   - A box no longer listed is dropped: its holds are written once more and
//     no longer, and no turn goes to it.
//   - A file that cannot be read, or is gone, leaves the boxes as they were
//     (config.Now), and the log says why.
//
// One line logs each reload, naming the boxes added, removed and changed.

// peerSetCheckEvery is how often a read of the peer list may stat the file.
const peerSetCheckEvery = time.Second

// PeerSetConfig is what serve gives a PeerSet.
type PeerSetConfig struct {
	// StateDir has config.json.
	StateDir string
	// HoldsPath is peer-holds.json. The first peer of the first read keeps
	// its holds there and every other one in peer-holds-<name>.json beside it,
	// the names the stand-in reads. Empty persists nothing.
	HoldsPath string
	// Generation ends every peer's persistence with the worker.
	Generation context.Context
	Logger     *slog.Logger
}

// PeerSet is the boxes as serve keeps them.
type PeerSet struct {
	cfg   PeerSetConfig
	every time.Duration
	next  atomic.Int64 // unix nanoseconds of the next stat
	mu    sync.Mutex   // one read at a time
	state atomic.Pointer[peerSetState]
}

type peerSetState struct {
	peers   []*RemotePool
	members map[string]*peerMember // by lower-case name
	// What was last read, so an unchanged file is not read again. One that
	// could not be used is: a chmod mends it and changes neither its size nor
	// its time. The same failure is not logged again.
	info   fs.FileInfo
	broken string
	// holdsOwner holds HoldsPath, "" when no member does.
	holdsOwner string
}

type peerMember struct {
	box       config.Box
	pool      *RemotePool
	stopHolds func()
}

// NewPeerSet reads the file once and returns the set.
func NewPeerSet(cfg PeerSetConfig) *PeerSet {
	if cfg.Generation == nil {
		cfg.Generation = context.Background()
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	ps := &PeerSet{cfg: cfg, every: peerSetCheckEvery}
	ps.state.Store(&peerSetState{members: map[string]*peerMember{}})
	ps.reload(true)
	ps.next.Store(time.Now().Add(ps.every).UnixNano())
	return ps
}

// Peers is the current peer set, re-reading the file first when it may have
// changed.
func (ps *PeerSet) Peers() []*RemotePool {
	now := time.Now().UnixNano()
	if next := ps.next.Load(); now >= next && ps.next.CompareAndSwap(next, now+int64(ps.every)) {
		ps.reload(false)
	}
	return ps.state.Load().peers
}

// reload reads the file when it changed since the last read.
func (ps *PeerSet) reload(startup bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	old := ps.state.Load()
	info := statFile(config.PathIn(ps.cfg.StateDir))
	if !startup && old.broken == "" && sameFile(old.info, info) {
		return
	}
	next := &peerSetState{members: map[string]*peerMember{}, info: info, holdsOwner: old.holdsOwner}
	settings, problems, broken, _ := config.Now(ps.cfg.StateDir) // serve does not start where nothing can be read
	if broken != nil {
		next.broken, problems = broken.Error(), nil
	}
	if !startup { // serve names what it found at the start itself
		if next.broken != old.broken && broken != nil {
			ps.cfg.Logger.Warn("config.json cannot be used; the boxes stay as they were", "error", broken)
		}
		for _, problem := range problems {
			ps.cfg.Logger.Warn("config.json: " + problem)
		}
	}
	var added, removed, changed []string
	var hold []func() // the new ones, once those that go have given up their files
	for i, box := range BoxesForTurns(settings) {
		key := strings.ToLower(box.Name)
		member := old.members[key]
		if member == nil || member.box != box {
			if member == nil {
				added = append(added, box.Name)
			}
			member = &peerMember{box: box, pool: poolOf(box)}
			hold = append(hold, func() { member.stopHolds = ps.persistHolds(next, member.pool, i == 0) })
		}
		next.members[key] = member
		next.peers = append(next.peers, member.pool)
	}
	// Boxes no longer in the set, or changed: their holds are written once
	// more, and a holds file they had is free for a new one.
	for _, key := range slices.Sorted(maps.Keys(old.members)) {
		member := old.members[key]
		if next.members[key] == member {
			continue
		}
		member.stopHolds()
		if next.holdsOwner == key {
			next.holdsOwner = ""
		}
		if next.members[key] != nil {
			changed = append(changed, member.box.Name)
		} else {
			removed = append(removed, member.box.Name)
		}
	}
	for _, begin := range hold {
		begin()
	}
	ps.state.Store(next)
	if !startup && len(added)+len(removed)+len(changed) > 0 {
		slices.Sort(added)
		ps.cfg.Logger.Info("the boxes changed", "boxes", len(next.peers), "added", strings.Join(added, ","),
			"removed", strings.Join(removed, ","), "changed", strings.Join(changed, ","))
	}
}

// persistHolds starts a fresh peer's holds file and returns what ends it.
// The first peer of a read gets HoldsPath while no member has it; every other
// one gets peer-holds-<name>.json, so no two peers ever write one file.
func (ps *PeerSet) persistHolds(next *peerSetState, p *RemotePool, first bool) (stop func()) {
	if ps.cfg.HoldsPath == "" {
		return func() {}
	}
	path := ps.cfg.HoldsPath
	if !first || next.holdsOwner != "" {
		ext := filepath.Ext(path)
		path = strings.TrimSuffix(path, ext) + "-" + p.name() + ext
	} else {
		next.holdsOwner = strings.ToLower(p.name())
	}
	gone := make(chan struct{})
	p.PersistHolds(ps.cfg.Generation, gone, path)
	return func() { close(gone) }
}

// statFile is path's FileInfo, nil when it cannot be had.
func statFile(path string) fs.FileInfo {
	info, _ := os.Stat(path)
	return info
}

// sameFile is the access-tokens.json rule: the same file, size and
// modification time, or both absent.
func sameFile(a, b fs.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

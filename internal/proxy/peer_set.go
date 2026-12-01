package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The peers file, re-read while serving (PATCHES §125). A daemon serving a
// person's live sessions must never be restarted to add or remove a peer, so
// serve keeps its peers file and the wake file beside it in a PeerSet. At most
// once a second, a read of the peer list stats both files, and either one
// changed (another file, size or modification time, the access-tokens.json
// rule) is read again:
//
//   - A peer whose entry is unchanged keeps its RemotePool, and with it its
//     breaker, holds, usage cache and wake state. Its wake command follows the
//     wake file.
//   - A new or changed entry is a new RemotePool. Its holds are persisted from
//     then on, and it dials over the tailnet if SUBROUTER_PEER_TAILNET names it.
//   - A peer no longer listed is dropped: its holds are written once more and
//     no longer, and no turn goes to it.
//   - A peers file that does not load keeps the last good set and logs why.
//     At startup there is no last good set, so it arms no peer, as before.
//     A wake file that does not load keeps every peer's current command.
//   - A peers file that is gone leaves the static peers (SUBROUTER_REMOTE_POOL)
//     in charge, as at a start with no file.
//
// One line logs each reload, naming the peers added, removed and changed.

// peerSetCheckEvery is how often a read of the peer list may stat the files.
const peerSetCheckEvery = time.Second

// PeerSetConfig is what serve gives a PeerSet.
type PeerSetConfig struct {
	// Path is the peers file. The wake file is PeerWakeFileFor(Path).
	Path string
	// Source names the peers file in a startup warning: the variable that
	// named it, or its path.
	Source string
	// Tailnet is SUBROUTER_PEER_TAILNET's value; a peer it names dials its
	// tailnet address first. OnTailnetError hears why a value was ignored.
	Tailnet        string
	OnTailnetError func(error)
	// HoldsPath is peer-holds.json. The first peer of the first read keeps
	// its holds there and every other one in peer-holds-<name>.json beside it,
	// the names the stand-in reads. HoldsPathTaken: a static peer writes
	// HoldsPath already, so no peer of the file does. Empty persists nothing.
	HoldsPath      string
	HoldsPathTaken bool
	// Generation ends every peer's persistence with the worker.
	Generation context.Context
	// Startup takes the first read's warnings, as serve printed them before
	// §125; Logger takes every later one and the reload line.
	Startup io.Writer
	Logger  *slog.Logger
}

// PeerSet is the peers file's peer set as serve keeps it.
type PeerSet struct {
	cfg   PeerSetConfig
	every time.Duration
	next  atomic.Int64 // unix nanoseconds of the next stat
	mu    sync.Mutex   // one read at a time
	state atomic.Pointer[peerSetState]
}

type peerSetState struct {
	// present: the peers file exists; its set, possibly empty, is the peer
	// set. Otherwise the static peers are.
	present bool
	peers   []*RemotePool
	members map[string]*peerMember // by lower-case name
	// What was last read, good or not, and why a stat failed, so an unchanged
	// file is not read, and an unchanged failure not logged, again.
	peersInfo, wakeInfo fs.FileInfo
	peersErr, wakeErr   string
	// holdsOwner holds HoldsPath, "" when no member does.
	holdsOwner string
}

type peerMember struct {
	entry     RemotePeerEntry
	pool      *RemotePool
	stopHolds context.CancelFunc
}

// NewPeerSet reads the files once and returns the set.
func NewPeerSet(cfg PeerSetConfig) *PeerSet {
	if cfg.Generation == nil {
		cfg.Generation = context.Background()
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Startup == nil {
		cfg.Startup = io.Discard
	}
	ps := &PeerSet{cfg: cfg, every: peerSetCheckEvery}
	ps.state.Store(&peerSetState{members: map[string]*peerMember{}})
	ps.reload(true)
	ps.next.Store(time.Now().Add(ps.every).UnixNano())
	return ps
}

// Peers is the current peer set, re-reading the files first when they may
// have changed. present is false while the peers file does not exist.
func (ps *PeerSet) Peers() (peers []*RemotePool, present bool) {
	now := time.Now().UnixNano()
	if next := ps.next.Load(); now >= next && ps.next.CompareAndSwap(next, now+int64(ps.every)) {
		ps.reload(false)
	}
	state := ps.state.Load()
	return state.peers, state.present
}

// reload reads the files when either changed since the last read.
func (ps *PeerSet) reload(startup bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	old := ps.state.Load()
	peersInfo, peersErr := statFile(ps.cfg.Path)
	wakePath := PeerWakeFileFor(ps.cfg.Path)
	wakeInfo, wakeErr := statFile(wakePath)
	if !startup && sameFile(old.peersInfo, peersInfo) && sameFile(old.wakeInfo, wakeInfo) &&
		old.peersErr == errText(peersErr) && old.wakeErr == errText(wakeErr) {
		return
	}
	warn := func(format string, args ...any) {
		if startup {
			fmt.Fprintf(ps.cfg.Startup, "subrouter: "+format+"\n", args...)
			return
		}
		ps.cfg.Logger.Warn(fmt.Sprintf(format, args...))
	}
	next := &peerSetState{members: map[string]*peerMember{}, peersInfo: peersInfo, wakeInfo: wakeInfo, holdsOwner: old.holdsOwner}

	// The peers file: its entries, or why they stand as they were.
	var entries []RemotePeerEntry
	var fresh []*RemotePool
	switch {
	case peersErr != nil:
		warn("%s: %v; the peers stay as they were", ps.cfg.Source, peersErr)
		next.present, next.peers, next.members = old.present, old.peers, old.members
	case peersInfo == nil:
		next.present = false
	default:
		file, err := ReadRemotePeersFile(ps.cfg.Path)
		var pools []*RemotePool
		if err == nil {
			pools, err = file.Pools()
		}
		if err != nil {
			if startup {
				warn("%s: %v; no remote peers are configured", ps.cfg.Source, err)
				next.present = true
			} else {
				warn("%s: %v; the last good peers stay", ps.cfg.Source, err)
				next.present, next.peers, next.members = old.present, old.peers, old.members
			}
			break
		}
		next.present = true
		entries = file.Peers
		for i, entry := range entries {
			key := strings.ToLower(pools[i].Name)
			if member, ok := old.members[key]; ok && member.entry == entry {
				next.members[key] = member
				next.peers = append(next.peers, member.pool)
				continue
			}
			next.members[key] = &peerMember{entry: entry, pool: pools[i]}
			next.peers = append(next.peers, pools[i])
			fresh = append(fresh, pools[i])
		}
	}

	// The wake file, for every peer now in the set.
	wakeChanged := ps.armWake(next, fresh, wakePath, wakeInfo, wakeErr, startup, warn)

	// Peers no longer in the set, or changed: their holds are written once
	// more, and a holds file they had is free for a fresh peer.
	var added, removed, changed []string
	for key, member := range old.members {
		if next.members[key] == member {
			continue
		}
		if member.stopHolds != nil {
			member.stopHolds()
		}
		if next.holdsOwner == key {
			next.holdsOwner = ""
		}
		if _, still := next.members[key]; still {
			changed = append(changed, member.pool.name())
		} else {
			removed = append(removed, member.pool.name())
		}
	}
	for key, member := range next.members {
		if old.members[key] == nil {
			added = append(added, member.pool.name())
		}
	}

	// Fresh peers: the tailnet, then their holds.
	if len(fresh) > 0 {
		ps.dialFreshOverTailnet(next.peers, fresh)
		for i, entry := range entries {
			member := next.members[strings.ToLower(strings.TrimSpace(entry.Name))]
			if slices.Contains(fresh, member.pool) {
				member.stopHolds = ps.persistHolds(next, member.pool, i == 0)
			}
		}
	}

	next.peersErr, next.wakeErr = errText(peersErr), errText(wakeErr)
	ps.state.Store(next)
	if !startup && (len(added)+len(removed)+len(changed) > 0 || len(wakeChanged) > 0 || old.present != next.present) {
		slices.Sort(added)
		slices.Sort(removed)
		slices.Sort(changed)
		file := "absent"
		if next.present {
			file = "present"
		}
		ps.cfg.Logger.Info("peers file reloaded", "path", ps.cfg.Path, "file", file, "peers", len(next.peers),
			"added", strings.Join(added, ","), "removed", strings.Join(removed, ","),
			"changed", strings.Join(changed, ","), "wake_changed", strings.Join(wakeChanged, ","))
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// armWake gives each peer of next its command from the wake file, and returns
// the peers whose command changed. A wake file that does not load leaves every
// kept peer its command and arms no new one.
func (ps *PeerSet) armWake(next *peerSetState, fresh []*RemotePool, path string, info fs.FileInfo, statErr error, startup bool, warn func(string, ...any)) (changed []string) {
	commands := map[string][]string{}
	switch {
	case statErr != nil:
		warn("%s: %v; no peer has a wake command", path, statErr)
		if !startup {
			return nil
		}
	case info != nil:
		file, err := ReadPeerWakeFile(path)
		if err != nil {
			warn("%s: %v; no peer has a wake command", path, err)
			if !startup {
				// The kept peers keep theirs; the new ones have none.
				return nil
			}
			break
		}
		var unknown []string
		for _, entry := range file.Peers {
			key := strings.ToLower(entry.Name)
			if next.members[key] == nil {
				unknown = append(unknown, entry.Name)
				continue
			}
			commands[key] = entry.Command
		}
		if len(unknown) > 0 && next.present {
			warn("%s names no configured peer %s; their wake commands are ignored", path, strings.Join(unknown, ", "))
		}
	}
	for key, member := range next.members {
		if member.pool.setWake(commands[key]) && !slices.Contains(fresh, member.pool) {
			changed = append(changed, member.pool.name())
		}
	}
	slices.Sort(changed)
	return changed
}

// dialFreshOverTailnet routes the fresh peers SUBROUTER_PEER_TAILNET names,
// judging the value against the whole set as serve's start does. A kept peer
// keeps the route it has.
func (ps *PeerSet) dialFreshOverTailnet(all, fresh []*RemotePool) {
	if strings.TrimSpace(ps.cfg.Tailnet) == "" {
		return
	}
	addrs, err := parsePeerTailnet(all, ps.cfg.Tailnet)
	if err != nil {
		if ps.cfg.OnTailnetError != nil {
			ps.cfg.OnTailnetError(err)
		}
		return
	}
	for _, p := range fresh {
		if addr, ok := addrs[p]; ok {
			p.dialTailnetFirst(addr, thisHost.onTailnet)
		}
	}
}

// persistHolds starts a fresh peer's holds file and returns what ends it.
// The first peer of a read gets HoldsPath while no member and no static peer
// has it; every other one gets peer-holds-<name>.json, so no two peers ever
// write one file.
func (ps *PeerSet) persistHolds(next *peerSetState, p *RemotePool, first bool) context.CancelFunc {
	if ps.cfg.HoldsPath == "" {
		return func() {}
	}
	path := ps.cfg.HoldsPath
	if !first || ps.cfg.HoldsPathTaken || next.holdsOwner != "" {
		ext := filepath.Ext(path)
		path = strings.TrimSuffix(path, ext) + "-" + p.name() + ext
	} else {
		next.holdsOwner = strings.ToLower(p.name())
	}
	ctx, cancel := context.WithCancel(ps.cfg.Generation)
	p.PersistHolds(ctx, path)
	return cancel
}

// statFile is path's FileInfo, nil when it does not exist.
func statFile(path string) (fs.FileInfo, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return info, err
}

// sameFile is the access-tokens.json rule: the same file, size and
// modification time, or both absent.
func sameFile(a, b fs.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

package relay

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/session"
)

const (
	// cacheLasts is how long a chat's place is worth waiting for: its prompt
	// cache lives for an hour after its last answer.
	cacheLasts = time.Hour
	// bodyUnasked is how long its box surely keeps it, and wants the body at
	// once.
	bodyUnasked = 50 * time.Minute
	placesKept  = 8192
)

// placeKey is a session, or one of its subagents, which is placed on its own,
// or a session as its client pinned it to an account.
type placeKey struct{ agent, session, subagent, pin string }

// place is the box that a chat was last answered on.
type place struct {
	box     string    // by its name: the list of boxes may change
	account string    // which of the box's accounts answered
	used    time.Time // on the wall clock, so that a sleep counts (PATCHES §54)
	small   bool      // only small requests were answered there so far
}

func (p place) warm() bool { return p.box != "" && time.Since(p.used) < cacheLasts }

// places is where each chat was last answered. A box still knows a warm one that
// is forgotten here.
type places struct {
	mu      sync.Mutex
	at      map[placeKey]place
	changed bool // since the last save
	files   map[string]onDisk
}

func (p *places) find(key placeKey) (place, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	at, ok := p.at[key]
	return at, ok
}

// set notes that a box has answered a turn of a chat. A small one, for a title or
// a summary, takes no chat away from the box where its cache is.
func (p *places) set(key placeKey, box, account string, small bool) {
	if key.session == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	was, known := p.at[key]
	if known = known && was.warm() && !was.small; small && known && was.box != box {
		return
	}
	p.changed = true
	p.keep(key, place{box, account, time.Now().Round(0), small && !known})
}

// touch keeps a chat warm on its box while something of it still runs there. One
// that has gone elsewhere meanwhile stays where it went.
func (p *places) touch(key placeKey, box string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if at, ok := p.at[key]; ok && at.box == box {
		at.used = time.Now().Round(0)
		p.at[key], p.changed = at, true
	}
}

// keep and noteFile want mu held.
func (p *places) keep(key placeKey, at place) {
	if p.at == nil {
		p.at = map[placeKey]place{}
	}
	p.at[key] = at
	if len(p.at) <= placesKept {
		return
	}
	// Half go, the longest unused first.
	used := make([]time.Time, 0, len(p.at))
	for _, known := range p.at {
		used = append(used, known.used)
	}
	slices.SortFunc(used, time.Time.Compare)
	middle := used[len(used)/2]
	maps.DeleteFunc(p.at, func(_ placeKey, known place) bool { return known.used.Before(middle) })
}

func (p *places) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.at)
}

// hold is a place as the daemon has kept it on disk since PATCHES §54, in one
// file for each box, a map by session. A front keeps the same files in the same
// form: it finds what the build before knew, and that build what this one knows.
// A machine that starts with no network yet can ask no box whose a session is,
// and would place each anew (the owner, 2026-10-09: "whenever I reset my
// computer, which session goes to which box gets reset").
type hold struct {
	Until      time.Time
	Account    string
	Peer       string
	Targeted   bool      `json:",omitempty"`
	AnsweredAt time.Time `json:",omitzero"`
}

// inKey joins a subagent's id to its session's (proxy.subagentSessionInfix).
const inKey = ":agent-"

// id is the session as a box knows it.
func (k placeKey) id() string {
	if k.subagent == "" {
		return k.session
	}
	return k.session + inKey + k.subagent
}

// Key is the chat as the daemon's own tables name it.
func (k placeKey) Key() string { return session.ScopedSessionKey(k.agent, k.id()) }

func placeKeyOf(key string) placeKey {
	agent, id, _ := strings.Cut(key, ":")
	if i := strings.LastIndex(id, inKey); i > 0 {
		return placeKey{agent: agent, session: id[:i], subagent: id[i+len(inKey):]}
	}
	return placeKey{agent: agent, session: id}
}

// subagentOf is the subagent whose turn this is, when it has a place of its own.
// A fork starts from its session's cached prompt and rides with it, and so does
// one whose id cannot be part of a key (PATCHES §115, §141).
func subagentOf(in *http.Request) (id string, rides bool) {
	id = strings.TrimSpace(in.Header.Get("X-Claude-Code-Agent-Id"))
	if id == "" {
		return "", false
	}
	if len(id) > 128 || strings.ContainsFunc(id, func(c rune) bool {
		return (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '.' && c != '_' && c != '-'
	}) || strings.TrimSpace(in.Header.Get("X-Claude-Code-Agent-Type")) == "fork" {
		return "", true
	}
	return id, false
}

// onDisk is what a file held when it was last read or written here.
type onDisk struct {
	info fs.FileInfo
	sum  [sha256.Size]byte
}

// load takes in what another front, or the daemon before there was one, wrote
// beside path. The later use of a chat stands. A file is read whatever it is
// called, and its places go by the box that each names: the list of boxes may
// have changed since.
func (p *places) load(path string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	ext := filepath.Ext(path)
	files, err := filepath.Glob(strings.TrimSuffix(path, ext) + "*" + ext)
	errs := []error{err}
	for _, file := range files {
		info, err := os.Stat(file)
		if known := p.files[file].info; err != nil || known != nil && os.SameFile(known, info) && known.Size() == info.Size() && known.ModTime().Equal(info.ModTime()) {
			continue
		}
		var saved map[string]hold
		raw, err := os.ReadFile(file)
		if err == nil {
			err = json.Unmarshal(raw, &saved)
		}
		if errs = append(errs, err); err != nil {
			continue
		}
		p.noteFile(file, info, raw)
		p.changed = true
		for key, h := range saved {
			at := place{h.Peer, h.Account, h.Until.Add(-cacheLasts), false}
			if at.warm() && at.used.After(p.at[placeKeyOf(key)].used) {
				p.keep(placeKeyOf(key), at)
			}
		}
	}
	return errors.Join(errs...)
}

func (p *places) noteFile(file string, info fs.FileInfo, raw []byte) {
	if p.files == nil {
		p.files = map[string]onDisk{}
	}
	p.files[file] = onDisk{info, sha256.Sum256(raw)}
}

// save writes the places on the far boxes, each box's into the file where the
// build before looks for it: the first box's at path, any other's beside it
// under its name. It reads the files first, since for some minutes after an
// update the front before this one writes them too (PATCHES §153.1). Two that
// have read each other's write the same, and then neither writes again.
func (p *places) save(path string, boxes []string) error {
	errs := []error{p.load(path)}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.changed {
		return errors.Join(errs...)
	}
	p.changed = false
	held := map[string]map[string]hold{}
	for _, box := range boxes {
		held[box] = map[string]hold{}
	}
	for key, at := range p.at {
		if on := held[at.box]; on != nil && at.warm() && key.pin == "" {
			on[key.Key()] = hold{Until: at.used.Add(cacheLasts), Account: at.account, Peer: at.box, Targeted: at.account != "", AnsweredAt: at.used}
		}
	}
	for i, box := range boxes {
		file := path
		if i > 0 {
			ext := filepath.Ext(path)
			file = strings.TrimSuffix(path, ext) + "-" + box + ext
		}
		raw, err := json.Marshal(held[box])
		if err == nil && p.files[file].sum == sha256.Sum256(raw) {
			continue
		}
		if err == nil {
			err = fsutil.WriteFileAtomic(file, raw, 0o600)
		}
		if err != nil {
			p.changed = true
			errs = append(errs, err)
			continue
		}
		if info, err := os.Stat(file); err == nil {
			p.noteFile(file, info, raw)
		}
	}
	return errors.Join(errs...)
}

package relay

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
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
	as      string    // the model as which it is served there, "" for the one that it asks for (AsHeader)
}

func (p place) warm() bool { return p.box != "" && time.Since(p.used) < cacheLasts() }

// places is where each chat was last answered. A box still knows a warm one that
// is forgotten here.
type places struct {
	mu      sync.Mutex
	at      map[placeKey]place
	changes int            // so far
	turns   map[string]int // how many of a chat's turns are here now, by its key in the daemon's tables
}

// begin counts a turn of the chat until the function that it returns is called.
func (p *places) begin(chat string) (end func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.turns == nil {
		p.turns = map[string]int{}
	}
	p.turns[chat]++
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.turns[chat]--; p.turns[chat] == 0 {
			delete(p.turns, chat)
		}
	}
}

func (p *places) find(key placeKey) (place, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	at, ok := p.at[key]
	return at, ok
}

// set notes where a turn of a chat was answered just now. A small one, for a title or
// a summary, takes no chat away from the box where its cache is.
func (p *places) set(key placeKey, at place) {
	if key.session == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	was, known := p.at[key]
	if known = known && was.warm() && !was.small; at.small && known && was.box != at.box {
		return
	}
	if at.small && known {
		at.as = was.as // a title says nothing of the model as which the chat is served
	}
	at.used, at.small = time.Now().Round(0), at.small && !known
	p.keep(key, at)
}

// touch keeps a chat warm on its box while something of it still runs there. One
// that has gone elsewhere meanwhile stays where it went.
func (p *places) touch(key placeKey, box string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if at, ok := p.at[key]; ok && at.box == box {
		at.used = time.Now().Round(0)
		p.at[key] = at
		p.changes++
	}
}

// keep wants mu held.
func (p *places) keep(key placeKey, at place) {
	if p.at == nil {
		p.at = map[placeKey]place{}
	}
	p.at[key] = at
	p.changes++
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
	Small      bool      `json:",omitempty"` // the build before passes over it
	As         string    `json:",omitempty"`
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

// PlacesFile is the daemon's file for the chats of its first box, in its state folder; the one of box b is peer-holds-b.json. The
// stand-in reads them by itself while the daemon is away, and a build finds there what the one before knew.
const PlacesFile = "peer-holds.json"

// Keep holds the places in the files at path and beside it, and what counts
// against a silent box in one more. It reads what was there, and goes on writing
// until the front ends. saved is closed once the last is written. A front that is
// leaving still places chats, and the next one has to know where (PATCHES §153.1).
func (f *Front) Keep(path string) (saved <-chan struct{}) {
	silences := filepath.Join(filepath.Dir(path), "silent-"+filepath.Base(path))
	var counted map[string]Silence
	raw, err := os.ReadFile(silences)
	if err == nil && json.Unmarshal(raw, &counted) == nil {
		for _, b := range far(f.boxes()) {
			b.mu.Lock()
			b.counted = counted[b.Name]
			b.mu.Unlock()
		}
	}
	var seen, whole string // the latest stamp that was looked at, and with the times
	var at time.Time       // when they were written
	save := func(leaving bool) (wrote bool) {
		var err error
		times := leaving || time.Since(at) >= timesEvery
		if now := f.places.stamp(path); now != seen || times && now != whole { // else nothing has changed, here or in the files
			seen = now
			if wrote, err = f.Save(path, times); err != nil {
				seen = ""
			} else if times {
				whole, at = now, time.Now()
			}
		}
		counted := map[string]Silence{}
		for _, b := range far(f.boxes()) {
			b.mu.Lock()
			if s := b.counted; !s.Began.IsZero() && !b.lastWord().After(s.Began) { // else it was heard since
				counted[b.Name] = s
			}
			b.mu.Unlock()
		}
		if now, _ := json.Marshal(counted); !bytes.Equal(now, raw) && (raw != nil || len(counted) > 0) {
			raw = now
			err = errors.Join(err, fsutil.WriteFileAtomic(silences, now, 0o600))
		}
		if err != nil {
			f.logger.Warn("the places of some sessions could not be kept", "path", path, "error", err)
		}
		return wrote
	}
	save(false)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for pause(f.life, saveEvery) {
			save(false)
		}
		// The next front may have read the files before this writes its last, and
		// write them after. So this one looks again until its own stands. A lock
		// would do too, and then a process that hangs would hold up the other.
		for range lastSaves {
			wrote := save(true)
			if time.Sleep(settles); !wrote {
				return
			}
		}
	}()
	return done
}

const (
	// A chat that begins or moves is in the files after saveEvery, and when each was answered
	// last after timesEvery: a crash loses no more than that. Each write has the disk of a Mac
	// write out all that it holds, twice, and somebody is answered every few seconds.
	saveEvery  = 5 * time.Second
	timesEvery = time.Minute
	settles    = 50 * time.Millisecond // more than a front needs from reading to writing
	lastSaves  = 10
)

// stamp is another one after each change of the places or of their files.
func (p *places) stamp(path string) string {
	p.mu.Lock()
	stamp := fmt.Sprint(p.changes)
	p.mu.Unlock()
	ext := filepath.Ext(path)
	files, _ := filepath.Glob(strings.TrimSuffix(path, ext) + "*" + ext)
	for _, file := range files {
		if info, err := os.Stat(file); err == nil {
			stamp += fmt.Sprint(" ", file, info.Size(), info.ModTime().UnixNano())
		}
	}
	return stamp
}

// Save brings this front's memory and the files together. The later use of a
// chat stands in both, so the order in which two fronts do it does not matter,
// and once they agree neither writes. Each box has a file, which is where the
// build before looks for it: the first box's at path, any other's beside it under
// its name. A file is read whatever it is called, and its places go by the box
// that each names, since the list of boxes may have changed. Without times a file stays as
// it is if a front that starts from it finds every chat where it is.
func (f *Front) Save(path string, times bool) (wrote bool, err error) {
	ext := filepath.Ext(path)
	beside := strings.TrimSuffix(path, ext)
	files, err := filepath.Glob(beside + "*" + ext)
	errs := []error{err}
	was, chatsWere := map[string][]byte{}, map[string]map[string]hold{}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		var saved map[string]hold
		if err == nil {
			err = json.Unmarshal(raw, &saved)
		}
		if errs = append(errs, err); err == nil {
			was[file], chatsWere[file] = raw, saved
			f.places.learn(saved)
		}
	}
	held, boxes := f.places.warm(), far(f.boxes())
	for _, box := range boxes {
		if held[box.Name] == nil {
			held[box.Name] = map[string]hold{} // its last chat may have left it
		}
	}
	for box, chats := range held {
		file := beside + "-" + box + ext
		if len(boxes) > 0 && box == boxes[0].Name {
			file = path
		}
		raw, err := json.Marshal(chats)
		if err == nil && (bytes.Equal(raw, was[file]) || !times && was[file] != nil && samePlaces(chatsWere[file], chats)) {
			continue
		}
		if err == nil {
			err = fsutil.WriteFileAtomic(file, raw, 0o600)
		}
		errs, wrote = append(errs, err), true
	}
	return wrote, errors.Join(errs...)
}

// samePlaces: only the times differ, and chats that are cold by now are gone.
func samePlaces(was, chats map[string]hold) bool {
	for key, h := range was {
		if _, still := chats[key]; !still && time.Now().Before(h.Until) {
			return false
		}
	}
	for key, h := range chats {
		before, known := was[key]
		if before.Until, before.AnsweredAt = h.Until, h.AnsweredAt; !known || before != h {
			return false
		}
	}
	return true
}

// learn takes in what a file says, where it is later than what is known.
func (p *places) learn(saved map[string]hold) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for name, h := range saved {
		key, at := placeKeyOf(name), place{box: h.Peer, account: h.Account, used: h.Until.Add(-cacheLasts()), small: h.Small, as: h.As}
		if at.warm() && at.used.After(p.at[key].used) {
			p.keep(key, at)
		}
	}
}

// warm is each warm chat on another box, by that box and by its key in the
// daemon's tables. Of a chat on this machine the daemon's own table knows more.
func (p *places) warm() map[string]map[string]hold {
	p.mu.Lock()
	defer p.mu.Unlock()
	held := map[string]map[string]hold{}
	for key, at := range p.at {
		if !at.warm() || key.pin != "" || at.box == ThisMachine {
			continue
		}
		if held[at.box] == nil {
			held[at.box] = map[string]hold{}
		}
		held[at.box][key.Key()] = hold{Until: at.used.Add(cacheLasts()), Account: at.account, Peer: at.box, Targeted: at.account != "", AnsweredAt: at.used, Small: at.small, As: at.as}
	}
	return held
}

// Place is the box where a chat was last answered, as the daemon's lists show it.
type Place struct {
	Box, Account string
	Used         time.Time
	As           string // the model as which it is served there (AsHeader)
}

// Place is where the chat with this key was last answered, if that was on another box.
func (f *Front) Place(key string) Place {
	at, _ := f.places.find(placeKeyOf(key))
	if at.box == ThisMachine {
		return Place{}
	}
	return Place{at.box, at.account, at.used, at.as}
}

// Places is each warm chat on another box, by its key in the daemon's tables.
func (f *Front) Places() map[string]Place {
	out := map[string]Place{}
	for box, chats := range f.places.warm() {
		for key, h := range chats {
			out[key] = Place{box, h.Account, h.AnsweredAt, h.As}
		}
	}
	return out
}

// Running is each chat with a turn here now, by its key in the daemon's tables, on whichever box it is.
func (f *Front) Running() map[string]bool {
	f.places.mu.Lock()
	defer f.places.mu.Unlock()
	out := make(map[string]bool, len(f.places.turns))
	for chat := range f.places.turns {
		out[chat] = true
	}
	return out
}

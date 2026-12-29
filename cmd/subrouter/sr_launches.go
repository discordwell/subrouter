package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/session"
)

// launchNote is what this machine keeps of an agent that sr started, also after its end: the folder, the process, when, and the
// chats in it. No daemon knows any of that. Upstream's sr wrote the same fields into the same folder, so its launches count too.
type launchNote struct {
	ID        string    `json:"id"`
	Agent     string    `json:"agent"`
	PID       int       `json:"pid"`
	Server    string    `json:"server,omitempty"`
	Pinned    bool      `json:"pinned,omitempty"`
	AccountID string    `json:"account_id,omitempty"`
	Resumes   string    `json:"resume_session_id,omitempty"`
	Cwd       string    `json:"cwd,omitempty"`
	StartedAt time.Time `json:"started_at"`
	EndedAt   time.Time `json:"ended_at,omitzero"`
	ExitError string    `json:"exit_error,omitempty"`
	Sessions  []string  `json:"sessions,omitempty"`
	// Served is what the daemon said of its chats when it had ended, by chat. The daemon forgets a chat, and this does not.
	Served map[string][]chatAccount `json:"served,omitempty"`
	resume string                   // the command that goes on with a chat of it, "" for sr claude --resume
}

// hosted is a launch whose chats this machine's daemon does not see, since credentials are stored in the hosted cmux.
func (n launchNote) hosted() bool { return n.Server != "" && n.Server != "local" }

// chatAccount is an account that served a chat, in the words of upstream's sr.
type chatAccount struct {
	Account string    `json:"account_id"`
	Label   string    `json:"label,omitempty"`
	From    time.Time `json:"from,omitzero"`
	To      time.Time `json:"to,omitzero"`
	Input   int64     `json:"input_tokens,omitempty"`
	Output  int64     `json:"output_tokens,omitempty"`
	USD     float64   `json:"cost_usd,omitempty"`
	// Unpriced is how many of the tokens are of a model without a list price.
	Unpriced int64 `json:"unpriced_tokens,omitempty"`
	// Since is from when all of it is counted, where the chat is older than the counting.
	Since time.Time `json:"counted_since,omitzero"`
}

// accountOf is where the daemon says that a chat is.
func accountOf(line proxy.ChatLine) chatAccount {
	return chatAccount{Account: line.Account, Label: chatPlaceName(line.Row, line.Account, line.On), From: line.Chosen.At}
}

// spentBy is what each account gave a chat, with its name.
func spentBy(spent []session.Spent, names map[[2]string]string) (accounts []chatAccount) {
	for _, s := range spent {
		name := cmp.Or(names[[2]string{s.On, s.Account}], s.Account)
		if s.On != "" {
			name += " on " + s.On
		}
		accounts = append(accounts, chatAccount{s.Account, name, s.From, s.To, s.InputTokens, s.OutputTokens, s.CostUSD, s.Unpriced, s.Since})
	}
	return accounts
}

// spentWords is that for a person, "" when nothing was counted.
func spentWords(accounts []chatAccount) string {
	var all chatAccount
	var each []string
	money := func(a chatAccount) string {
		switch {
		case a.Unpriced == a.Input+a.Output:
			return ", no list price"
		case a.Unpriced > 0:
			return fmt.Sprintf(", %s and %s tokens without a list price", listPrice(a.USD), tokenFigure(a.Unpriced))
		}
		return ", " + listPrice(a.USD)
	}
	for _, a := range accounts {
		if a.Since.After(all.Since) {
			all.Since = a.Since
		}
		if a.Input+a.Output == 0 {
			continue
		}
		all.Input, all.Output, all.USD, all.Unpriced = all.Input+a.Input, all.Output+a.Output, all.USD+a.USD, all.Unpriced+a.Unpriced
		each = append(each, fmt.Sprintf("%s %s%s", a.Label, tokenFigure(a.Input+a.Output), money(a)))
	}
	if len(each) == 0 {
		return ""
	}
	words := fmt.Sprintf("%s tokens in / %s out%s", tokenFigure(all.Input), tokenFigure(all.Output), money(all))
	if !all.Since.IsZero() {
		words += ", counted since " + clockWords(all.Since, time.Now())
	}
	if len(each) > 1 {
		words += ": " + strings.Join(each, " · ")
	}
	return words
}

// launchesKept is how many launches are remembered. Past it a tenth goes, the oldest ones, so not every launch has to look.
const launchesKept = 5000

func launchFile(storeDir, id string) string {
	return filepath.Join(storeDir, "session-accounts", "launches", filepath.Base(id)+".json")
}

// launchHeld is a file that sr holds locked while its agent runs. The system lets go of it however sr ends, so nobody has to go
// by a process number, which another process may have by now.
func launchHeld(storeDir, id string) string {
	return strings.TrimSuffix(launchFile(storeDir, id), ".json") + ".held"
}

func newLaunchID() string {
	random := make([]byte, 8)
	_, _ = rand.Read(random)
	return hex.EncodeToString(random)
}

// runningLaunch is a launch whose agent runs.
type runningLaunch struct {
	launchNote
	storeDir string
	held     *fsutil.Lock
}

// begin writes the note as the agent starts. One that cannot be written is lost, and the agent runs all the same.
func (n launchNote) begin(storeDir string) *runningLaunch {
	clearOldLaunches(storeDir)
	n.PID, n.StartedAt = os.Getpid(), time.Now().UTC()
	n.Cwd, _ = filepath.Abs(n.Cwd) // "" is the folder that this command runs in
	if daemon := strings.TrimSpace(os.Getenv("SUBROUTER_LOCAL_BASE_URL")); daemon != "" || n.hosted() {
		chatNote{Daemon: daemon, Server: n.Server}.write(chatNoteFile(storeDir, n.ID))
	}
	held, err := fsutil.TryLockFile(launchHeld(storeDir, n.ID)) // first: without an end or a lock the launch would count as crashed
	if err != nil {
		_ = os.Remove(launchHeld(storeDir, n.ID)) // where nobody can lock a file, nobody knows whether it runs
	}
	n.write(storeDir)
	return &runningLaunch{n, storeDir, held}
}

// ended writes down that the agent has ended, and which chats it had.
func (l *runningLaunch) ended(ran error) chatNote {
	l.EndedAt = time.Now().UTC()
	if ran != nil {
		l.ExitError = ran.Error()
	}
	path := chatNoteFile(l.storeDir, l.ID)
	note := readChatNote(path)
	l.Sessions = note.Chats
	l.write(l.storeDir)
	_ = os.Remove(path)
	if l.held != nil {
		_ = l.held.Close()
		_ = os.Remove(launchHeld(l.storeDir, l.ID))
	}
	return note
}

func (n launchNote) write(storeDir string) {
	if body, err := json.Marshal(n); err == nil && os.MkdirAll(filepath.Dir(launchFile(storeDir, n.ID)), 0o700) == nil {
		_ = fsutil.WriteFileAtomic(launchFile(storeDir, n.ID), body, 0o600)
	}
}

func readLaunch(path string) (n launchNote, ok bool) {
	body, err := os.ReadFile(path)
	return n, err == nil && json.Unmarshal(body, &n) == nil && n.ID != ""
}

// lookedAt is a launch and what became of it. Neither running nor crashed without an end is one of upstream's sr, which held no lock.
type lookedAt struct {
	launchNote
	running, crashed bool
}

func lookAtLaunch(storeDir, path string) (at lookedAt, ok bool) {
	if at.launchNote, ok = readLaunch(path); !ok || !at.EndedAt.IsZero() {
		return at, ok
	}
	note := readChatNote(chatNoteFile(storeDir, at.ID))
	at.Sessions = append(at.Sessions, note.Chats...)
	if note.Line.Account != "" {
		at.Served = map[string][]chatAccount{note.Chat: {accountOf(note.Line)}}
	}
	held := launchHeld(storeDir, at.ID)
	if _, err := os.Stat(held); err == nil {
		once, cancel := context.WithCancel(context.Background())
		cancel()
		lock, err := fsutil.ShareLockFile(once, held)
		if at.running = errors.Is(err, context.Canceled); err == nil {
			_ = lock.Close()
			at.crashed = true
		}
	}
	if !at.running { // it may have ended since the first look
		if now, read := readLaunch(path); read && !now.EndedAt.IsZero() {
			return lookedAt{launchNote: now}, true
		}
	}
	return at, true
}

// launchesByChat is the last launch of each chat that a launch here is known for, by agent and chat.
func launchesByChat(storeDir string) map[[2]string]lookedAt {
	last := map[[2]string]lookedAt{}
	paths, _ := filepath.Glob(launchFile(storeDir, "*"))
	for _, path := range paths {
		at, ok := lookAtLaunch(storeDir, path)
		if !ok {
			continue
		}
		for _, chat := range at.Sessions {
			if key := [2]string{at.Agent, chat}; at.StartedAt.After(last[key].StartedAt) {
				last[key] = at
			}
		}
	}
	return last
}

// sharedLaunch is the launch of `sr codex` whose chat had a turn in dir. The launches on the shared home have one Codex daemon,
// whose hook knows the chat and the folder and not the launch. So it is the running one that has the chat already, and else the
// one that began last in that folder.
func sharedLaunch(storeDir, dir, chat string) string {
	paths, _ := filepath.Glob(launchFile(storeDir, sharedLaunchID(dir)+"-*"))
	var last lookedAt
	for _, path := range paths {
		at, ok := lookAtLaunch(storeDir, path)
		if !ok || !at.running {
			continue
		}
		if slices.Contains(at.Sessions, chat) {
			return at.ID
		}
		if at.StartedAt.After(last.StartedAt) {
			last = at
		}
	}
	return last.ID
}

// clearOldLaunches bounds what is kept. A chat note is of use as long as its launch has not written down its chats itself.
func clearOldLaunches(storeDir string) {
	notes, _ := filepath.Glob(chatNoteFile(storeDir, "*"))
	for _, path := range notes {
		id := strings.TrimSuffix(filepath.Base(path), ".json")
		if info, err := os.Stat(path); err == nil && time.Since(info.ModTime()) > 7*24*time.Hour {
			if launch, ok := readLaunch(launchFile(storeDir, id)); !ok || !launch.EndedAt.IsZero() {
				_ = os.Remove(path)
			}
		}
	}
	paths, _ := filepath.Glob(launchFile(storeDir, "*"))
	if len(paths) <= launchesKept {
		return
	}
	type aged struct {
		id   string
		last time.Time
	}
	var all []aged
	for _, path := range paths {
		if info, err := os.Stat(path); err == nil {
			all = append(all, aged{strings.TrimSuffix(filepath.Base(path), ".json"), info.ModTime()})
		}
	}
	slices.SortFunc(all, func(a, b aged) int { return cmp.Compare(a.last.UnixNano(), b.last.UnixNano()) })
	for _, old := range all[:max(len(all)-launchesKept*9/10, 0)] {
		for _, path := range []string{launchFile(storeDir, old.id), launchHeld(storeDir, old.id), chatNoteFile(storeDir, old.id)} {
			_ = os.Remove(path)
		}
	}
}

package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/fsutil"
)

// How the sessions and their file keep in step (PATCHES §154).
//
// Every read is served from memory. A file that another process has replaced is
// read again first, and what this process has not saved yet is made to it too.
//
// A change is in memory at once. A store as NewStore opens it, as the CLI uses
// one, saves each change before the method that made it returns. The daemon
// saves behind (SaveBehind): a timer saves all changes since the last save
// together, a placement within placementSavedWithin and a time of use within
// timesSavedWithin. That is what a crash can lose, and nothing else: a process
// that leaves saves first (SaveAtOnce).
const (
	placementSavedWithin = time.Second
	timesSavedWithin     = time.Minute
	// saveRetriedAfter is how long after a save that failed the next one runs.
	saveRetriedAfter = 5 * time.Second
)

// SaveBehind has a timer save the changes made from now on, several together,
// instead of each before its method returns.
func (s *Store) SaveBehind() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.behind = true
}

// SaveAtOnce ends SaveBehind: it saves what is not saved yet, and every later
// change is saved before its method returns. A process calls it when it starts
// to leave, so that the one that takes over reads all it knows. A store that
// cannot save goes on saving behind, which keeps what it has.
func (s *Store) SaveAtOnce() error {
	if err := s.saveWith(nil); err != nil {
		return err
	}
	s.mu.Lock()
	s.behind = false
	s.mu.Unlock()
	return s.saveWith(nil)
}

// read runs look on the sessions as they are now.
func (s *Store) read(look func()) {
	s.mu.Lock()
	s.refreshLocked()
	look()
	stale := !s.behind && s.saveAt.IsZero() && s.staleLocked()
	s.mu.Unlock()
	if stale {
		// Best effort: the next read or change tries again.
		_ = s.saveWith(nil)
	}
}

// edit runs change, which reports whether it changed anything, on the sessions
// as they are now. The file has the change when edit returns, or within within
// when the store saves behind.
func (s *Store) edit(within time.Duration, change func(now time.Time) bool) error {
	s.mu.Lock()
	if !s.behind {
		s.mu.Unlock()
		return s.said(s.saveWith(change))
	}
	defer s.mu.Unlock()
	s.refreshLocked()
	if change(time.Now().UTC()) {
		s.saveWithinLocked(within)
	}
	return nil
}

// saveWith runs change, when there is one, on the sessions as they are now,
// and writes the file if it lacks anything.
func (s *Store) saveWith(change func(now time.Time) bool) error {
	s.saving.Lock()
	defer s.saving.Unlock()
	lock, err := lockSessionStore(s.path)
	if err != nil {
		return err
	}
	defer lock.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	if change != nil {
		change(time.Now().UTC())
	}
	return s.writeLocked()
}

// saveWithinLocked has the timer save within this long from now.
func (s *Store) saveWithinLocked(within time.Duration) {
	at := time.Now().Add(within)
	if !s.saveAt.IsZero() && !at.Before(s.saveAt) {
		return
	}
	s.saveAt = at
	if s.timer == nil {
		s.timer = time.AfterFunc(within, s.saveOnTimer)
		return
	}
	s.timer.Reset(within)
}

// said is what a save came to. The log has a failure once, until the file is
// written again: one turn changes its chat's record several times, and none fails
// over it.
func (s *Store) said(err error) error {
	if err != nil && !s.failing.Swap(true) {
		slog.Warn("sessions not saved; this process goes on and tries again", "path", s.path, "error", err)
	}
	return err
}

func (s *Store) saveOnTimer() {
	s.mu.Lock()
	due := !s.saveAt.IsZero()
	s.mu.Unlock()
	if !due { // something else has saved it all, as before a tenant's folder goes
		return
	}
	if s.said(s.saveWith(nil)) == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saveAt = time.Time{}
	s.saveWithinLocked(saveRetriedAfter)
}

// staleLocked reports that the file lacks something this process has.
func (s *Store) staleLocked() bool {
	return s.torn || len(s.data.unsaved) > 0
}

// currentLocked reports that data is what the file holds, unsaved changes
// aside.
func (s *Store) currentLocked() bool {
	if s.writing {
		return true
	}
	file, err := os.Stat(s.path)
	if !s.known || err != nil {
		return s.known && s.onDisk == nil && errors.Is(err, os.ErrNotExist)
	}
	return s.onDisk != nil && os.SameFile(file, s.onDisk) &&
		file.ModTime().Equal(s.onDisk.ModTime()) && file.Size() == s.onDisk.Size()
}

// refreshLocked reads the file again if it is not current, and drops what has
// expired. It needs no lock file, because a write replaces the file whole. A
// file it cannot read or parse is the next save's to deal with.
func (s *Store) refreshLocked() {
	if !s.currentLocked() {
		if body, file, err := s.readFile(); err == nil {
			_ = s.adoptLocked(body, file)
		}
	}
	s.sweepLocked()
	switch {
	case !s.behind:
	case s.torn:
		s.saveWithinLocked(placementSavedWithin)
	case len(s.data.unsaved) > 0:
		s.saveWithinLocked(timesSavedWithin)
	}
}

// loadLocked is refreshLocked for a caller that holds the lock file. It fails
// when the file cannot be read, and recovers one that does not parse.
func (s *Store) loadLocked() error {
	if !s.currentLocked() {
		body, file, err := s.readFile()
		if err != nil {
			return err
		}
		if err := s.adoptLocked(body, file); err != nil {
			// Refusing to load fails NewStore -- fatal to `serve` and to
			// loading a tenant, so launchd/systemd restart the daemon into the
			// same parse error forever -- and fails every later change. So keep
			// the bytes for inspection and carry on.
			return s.recoverCorruptLocked(body, err)
		}
	}
	s.sweepLocked()
	return nil
}

// readFile is the file's content and the file it was read from, or nil and nil
// when there is none.
func (s *Store) readFile() (body []byte, file os.FileInfo, err error) {
	open, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer open.Close()
	if file, err = open.Stat(); err != nil {
		return nil, nil, err
	}
	body, err = io.ReadAll(open)
	return body, file, err
}

// adoptLocked makes data what body, read from file, holds, with the changes
// this process has not saved. It changes nothing when body does not parse.
func (s *Store) adoptLocked(body []byte, file os.FileInfo) error {
	var loaded map[string]Assignment
	if file != nil {
		if err := json.Unmarshal(body, &loaded); err != nil {
			s.torn = true
			return err
		}
	}
	data := loadedTable(loaded, time.Now().UTC())
	data.redo(s.data)
	s.data, s.onDisk, s.known, s.torn = data, file, true, false
	s.swept = time.Time{}
	return nil
}

// writeLocked replaces the file, unless it lacks nothing. The caller holds
// saving, the lock file and mu. It lets go of mu while it waits for the disk,
// so requests go on; what they change meanwhile is for the next save.
func (s *Store) writeLocked() error {
	s.saveAt = time.Time{}
	if !s.staleLocked() {
		return nil
	}
	changed := s.data.unsaved
	rows := map[string]*Assignment{}
	if s.lines.of == nil || s.lines.of != s.onDisk {
		s.lines.pieces = nil
		for key, row := range s.data.rows {
			rows[key] = &row
		}
	} else {
		for key := range changed {
			if row, ok := s.data.rows[key]; ok {
				rows[key] = &row
			} else {
				rows[key] = nil
			}
		}
	}
	s.data.unsaved, s.writing = nil, true
	s.mu.Unlock()

	body, err := s.lines.with(rows)
	if err == nil {
		// A unique temp file, fsynced before its rename, then a directory sync:
		// written without the syncs, a power loss could leave a zero-length
		// file (APFS may commit the rename before the data). On macOS each is
		// an F_FULLFSYNC, measured at 15 ms median and 208 ms worst.
		write := s.writeFile
		if write == nil {
			write = fsutil.WriteFileAtomic
		}
		err = write(s.path, body, 0o600)
	}
	var file os.FileInfo
	if err == nil {
		file, _ = os.Stat(s.path)
	}

	s.mu.Lock()
	s.writing = false
	s.onDisk, s.known, s.lines.of = file, file != nil, file
	if err == nil {
		s.torn = false
		s.failing.Store(false)
		return nil
	}
	if !s.behind {
		// The caller hears of it, and the next look reads what the file holds.
		s.data.unsaved = nil
		return err
	}
	if s.data.unsaved == nil {
		s.data.unsaved = map[string]*Assignment{}
	}
	maps.Copy(s.data.unsaved, changed)
	return err
}

// savedLines is the file as this process last wrote it, in one piece for each
// session, so that a save encodes only the sessions that changed.
type savedLines struct {
	// of is that write's file. The pieces are good while Store.onDisk is it.
	of     os.FileInfo
	pieces []savedLine
	body   []byte
}

type savedLine struct {
	key  string
	text []byte
}

// with is the file with rows in it, nil for a session that is gone: the bytes
// json.MarshalIndent gives for all of them. They are good until the next call.
func (l *savedLines) with(rows map[string]*Assignment) ([]byte, error) {
	for _, key := range slices.Sorted(maps.Keys(rows)) {
		at, found := slices.BinarySearchFunc(l.pieces, key, func(piece savedLine, key string) int { return strings.Compare(piece.key, key) })
		if rows[key] == nil {
			if found {
				l.pieces = slices.Delete(l.pieces, at, at+1)
			}
			continue
		}
		name, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}
		row, err := json.MarshalIndent(rows[key], "  ", "  ")
		if err != nil {
			return nil, err
		}
		piece := savedLine{key, slices.Concat([]byte("\n  "), name, []byte(": "), row)}
		if found {
			l.pieces[at] = piece
		} else {
			l.pieces = slices.Insert(l.pieces, at, piece)
		}
	}
	l.body = append(l.body[:0], '{')
	for i, piece := range l.pieces {
		if i > 0 {
			l.body = append(l.body, ',')
		}
		l.body = append(l.body, piece.text...)
	}
	if len(l.pieces) > 0 {
		l.body = append(l.body, '\n')
	}
	l.body = append(l.body, '}')
	return l.body, nil
}

// recoverCorruptLocked replaces an unparseable sessions.json. The caller holds
// the session store lock, so no other process writes s.path meanwhile.
//
// Upstream (#369) always starts EMPTY here. That is the only choice for a
// process with nothing in memory -- a daemon starting after the crash that
// left the file torn -- but a running daemon meets a torn file too. Starting
// empty there would drop every warm session's assignment, so each one's next
// turn would be re-picked cold: a move that is not an eviction, which the
// hour-long warm rule (PATCHES.md sections 20, 21 and 28) forbids. A running
// daemon's in-memory assignments are the newest state anyone still has, so it
// keeps them and writes them over the torn file instead.
//
// The two paths differ in how the file is replaced, on purpose:
//
//   - Nothing to keep: upstream's rename aside. A rename writes no file data,
//     so a daemon starting on a torn file does not also need room for a
//     rewrite, and the next Put creates the file.
//   - Assignments to keep: copy the torn bytes aside, then atomically replace
//     the live file with memory. The live file is never absent, and if the
//     rewrite fails the torn file stays where it was, so the next access
//     retries and memory survives. Renaming it away first would instead let
//     that next access read "no file", which (rightly, for an operator's `rm`)
//     means "no assignments" -- wiping memory on exactly the failing disk
//     where the re-picks' own writes then fail as well.
//
// Residual, accepted: another process with nothing in memory (`sr` reading
// SUBROUTER_SESSIONS) that reaches the torn file before the running daemon
// does still starts it empty, and the daemon then reloads that. Our own
// writers cannot tear the file while running (every one holds the flock and
// renames a synced temp file), so reaching that needs an out-of-band writer.
func (s *Store) recoverCorruptLocked(body []byte, parseErr error) error {
	aside := fmt.Sprintf("%s.corrupt-%d", s.path, time.Now().UnixNano())
	if len(s.data.rows) == 0 {
		if err := os.Rename(s.path, aside); err != nil {
			return fmt.Errorf("parse %s: %w (quarantine failed: %v)", s.path, parseErr, err)
		}
		if err := fsutil.SyncDir(filepath.Dir(s.path)); err != nil {
			return fmt.Errorf("sync %s after quarantine: %w", filepath.Dir(s.path), err)
		}
		slog.Warn("session store is corrupt; moved it aside and starting with no sticky assignments",
			"path", s.path, "error", parseErr, "moved_to", aside)
		return s.adoptLocked(nil, nil)
	}
	if err := os.WriteFile(aside, body, 0o600); err != nil {
		_ = os.Remove(aside)
		return fmt.Errorf("parse %s: %w (quarantine failed: %v)", s.path, parseErr, err)
	}
	if err := s.writeLocked(); err != nil {
		// The torn file is still live and memory is intact; the next access
		// retries. Drop this copy so a failing disk does not collect one per
		// proxied request.
		_ = os.Remove(aside)
		return fmt.Errorf("parse %s: %w (rewrite from memory failed: %v)", s.path, parseErr, err)
	}
	slog.Warn("session store is corrupt; kept this process's assignments and rewrote the store from them",
		"path", s.path, "error", parseErr, "copied_to", aside, "assignments", len(s.data.rows))
	return nil
}

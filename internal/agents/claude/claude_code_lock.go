package claude

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/fsutil"
)

// Claude Code's own refresh lock, which subrouter takes before it rotates a
// profile's chain (PATCHES §129).
//
// Claude Code run on a profile's config directory (`sr claude run`, or
// `claude remote-control` with CLAUDE_CONFIG_DIR set to it) refreshes the same
// login the daemon serves. A refresh rotates the refresh token, so whichever
// of the two refreshes second presents a spent token; Claude Code answers a
// refused refresh by clearing the login from the store both read. Claude Code
// serializes its refreshes with proper-lockfile directories, read from its
// 2.1.332 bundle and its syscalls:
//
//   - `<configDir>/.oauth_refresh.lock`, then the legacy
//     `<realpath(configDir)>.lock` beside the directory. A legacy lock that is
//     held makes it give the first one back and wait; one that cannot be made
//     for any other reason is skipped.
//   - mkdir takes a lock. A lock whose mtime is more than 60 s old is stale:
//     removed and taken. The holder touches its mtime every 5 s, so a live
//     holder is never stale.
//   - Under both it re-reads the credential: an access token other than the
//     one it set out to refresh is adopted, and nothing is refreshed.
//
// Taking the same directories the same way, and re-reading under them, makes
// whichever comes second adopt what the first wrote.
const (
	claudeCodeRefreshLockName = ".oauth_refresh.lock"
	claudeCodeLockStale       = 60 * time.Second
	claudeCodeLockPoll        = 100 * time.Millisecond
)

// claudeCodeLockWait bounds the wait for a lock Claude Code holds. It holds
// one for one token exchange, so this is time for that exchange and its
// write; a refresh that is still waiting gives up with no verdict, and the
// next caller tries again. Vars so a test can shorten them.
var (
	claudeCodeLockWait  = 10 * time.Second
	claudeCodeLockTouch = 5 * time.Second
)

// errClaudeCodeRefreshing is a refresh given up because Claude Code held its
// refresh lock for the whole wait. It reaches callers as
// ErrCredentialUnchecked: nothing was learned about the account.
var errClaudeCodeRefreshing = errors.New("Claude Code is refreshing this profile's login")

// claudeCodeLock is Claude Code's refresh lock on one config directory, held
// by this process: the directories it made, and the touch that keeps them
// fresh until release.
type claudeCodeLock struct {
	mu   sync.Mutex
	dirs []*claudeCodeLockDir // the main lock, then the legacy one when made
	stop chan struct{}
	done chan struct{}
}

// claudeCodeLockDir is one lock directory this process made. made and mtime
// tell it from a directory someone else made at the same path after taking
// this one over as stale.
type claudeCodeLockDir struct {
	path  string
	made  os.FileInfo
	mtime time.Time
}

func claudeCodeLockPaths(configDir string) (main, legacy string) {
	resolved := configDir
	if path, err := filepath.EvalSymlinks(configDir); err == nil {
		resolved = path
	}
	return filepath.Join(configDir, claudeCodeRefreshLockName), filepath.Clean(resolved) + ".lock"
}

// lockClaudeCode takes Claude Code's refresh lock on configDir, waiting while
// Claude Code holds it, up to claudeCodeLockWait or ctx. Every error is
// ErrCredentialUnchecked: a lock not taken says nothing about the account, and
// nothing may rotate the chain without it.
func lockClaudeCode(ctx context.Context, configDir string) (*claudeCodeLock, error) {
	mainPath, legacyPath := claudeCodeLockPaths(configDir)
	deadline := time.Now().Add(claudeCodeLockWait)
	for {
		main, busy, err := takeClaudeCodeLockDir(mainPath, claudeCodeLockStale)
		if err != nil {
			return nil, credentialUnchecked(fmt.Errorf("take Claude Code's refresh lock: %w", fsutil.WithoutPath(err)))
		}
		if !busy {
			legacy, legacyBusy, legacyErr := takeClaudeCodeLockDir(legacyPath, claudeCodeLockStale)
			switch {
			case legacyErr != nil:
				slog.Debug("Claude Code's legacy refresh lock could not be made; going on without it, as Claude Code does",
					"config_dir", filepath.Clean(configDir), "error", fsutil.WithoutPath(legacyErr))
				return holdClaudeCodeLock(main), nil
			case !legacyBusy:
				return holdClaudeCodeLock(main, legacy), nil
			}
			main.remove()
		}
		if !time.Now().Before(deadline) {
			return nil, credentialUnchecked(fmt.Errorf("%w: its refresh lock is still held after %s, so this refresh is left for a later caller",
				errClaudeCodeRefreshing, claudeCodeLockWait))
		}
		timer := time.NewTimer(claudeCodeLockPoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, credentialUnchecked(fmt.Errorf("wait for Claude Code's refresh lock: %w", ctx.Err()))
		case <-timer.C:
		}
	}
}

// takeClaudeCodeLockDir is one proper-lockfile attempt: mkdir, and on a
// directory already there, take it over only when its mtime is stale. busy
// means someone holds it.
func takeClaudeCodeLockDir(path string, stale time.Duration) (dir *claudeCodeLockDir, busy bool, err error) {
	for attempt := 0; attempt < 2; attempt++ {
		err := os.Mkdir(path, 0o700)
		if err == nil {
			info, err := os.Stat(path)
			if err != nil {
				_ = os.Remove(path)
				return nil, false, err
			}
			return &claudeCodeLockDir{path: path, made: info, mtime: info.ModTime()}, false, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, false, err
		}
		seen, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue // released between the mkdir and the stat
		}
		if err != nil {
			return nil, false, err
		}
		if attempt > 0 || time.Since(seen.ModTime()) <= stale {
			return nil, true, nil
		}
		// Stale: its holder stopped touching it. Removed only if it is still
		// that directory, so a lock another contender has just made in its
		// place is left alone.
		if again, err := os.Stat(path); err != nil || !os.SameFile(again, seen) || !again.ModTime().Equal(seen.ModTime()) {
			return nil, true, nil
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, false, err
		}
		slog.Warn("Claude Code's lock was stale; took it over",
			"lock", path, "untouched_for", time.Since(seen.ModTime()).Round(time.Second))
	}
	return nil, true, nil
}

// Claude Code makes every write to its store under one more lock directory,
// `<configDir>/.storage-write.lock`, stale after 15 s: its rotation, and the
// writes that change a login without rotating it (the plan it records, the
// account ids, the clear of a refused login). Each of those reads the store,
// compares the refresh token it read, and writes. A rotation subrouter wrote
// between that read and that write was overwritten with the spent refresh
// token, so subrouter's rotation write takes this lock too.
const (
	claudeCodeStoreLockName  = ".storage-write.lock"
	claudeCodeStoreLockStale = 15 * time.Second
)

// claudeCodeStoreLockWait bounds the wait for it. Claude Code holds it for
// one read and one write. A var so a test can shorten it.
var claudeCodeStoreLockWait = 5 * time.Second

// lockClaudeCodeStore takes Claude Code's store lock on configDir for a look
// at the file and the item together and for a write. A holder that does not let
// go ends neither a turn nor a login whose only copy is in hand: nil, logged,
// and the caller goes on without it.
func lockClaudeCodeStore(ctx context.Context, configDir string) *claudeCodeLock {
	path := filepath.Join(configDir, claudeCodeStoreLockName)
	deadline := time.Now().Add(claudeCodeStoreLockWait)
	for {
		dir, busy, err := takeClaudeCodeLockDir(path, claudeCodeStoreLockStale)
		if err == nil && !busy {
			return holdClaudeCodeLock(dir)
		}
		if err == nil && time.Now().Before(deadline) {
			timer := time.NewTimer(claudeCodeLockPoll)
			select {
			case <-ctx.Done():
				timer.Stop()
				err = ctx.Err()
			case <-timer.C:
				continue
			}
		}
		if err == nil {
			err = fmt.Errorf("held for all of %s", claudeCodeStoreLockWait)
		}
		slog.Warn("Claude Code's store lock not taken; going on without it",
			"config_dir", filepath.Clean(configDir), "error", err)
		return nil
	}
}

func holdClaudeCodeLock(dirs ...*claudeCodeLockDir) *claudeCodeLock {
	l := &claudeCodeLock{dirs: dirs, stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(l.done)
		ticker := time.NewTicker(claudeCodeLockTouch)
		defer ticker.Stop()
		for {
			select {
			case <-l.stop:
				return
			case now := <-ticker.C:
				l.touch(now)
			}
		}
	}()
	return l
}

// touch gives each lock directory this process still holds a fresh mtime, as
// proper-lockfile's update does, so Claude Code never reads it as stale.
func (l *claudeCodeLock) touch(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, dir := range l.dirs {
		if !dir.ours() {
			continue
		}
		if err := os.Chtimes(dir.path, now, now); err != nil {
			slog.Warn("Claude Code's lock could not be touched", "lock", dir.path, "error", fsutil.WithoutPath(err))
			continue
		}
		if info, err := os.Stat(dir.path); err == nil {
			dir.mtime = info.ModTime()
		}
	}
}

// held reports whether every lock directory this process made is still the
// one it made. A refresh checks it just before it presents the refresh token:
// a holder that stalled past the stale threshold may have been taken over.
func (l *claudeCodeLock) held() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, dir := range l.dirs {
		if !dir.ours() {
			return false
		}
	}
	return true
}

// release stops the touch and removes the directories, the legacy one first
// as Claude Code does, each only while it is still the one this process made.
func (l *claudeCodeLock) release() {
	if l == nil {
		return
	}
	close(l.stop)
	<-l.done
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.dirs) - 1; i >= 0; i-- {
		dir := l.dirs[i]
		if _, err := os.Lstat(dir.path); errors.Is(err, fs.ErrNotExist) {
			continue // gone with the profile a move removed under it
		}
		if !dir.ours() {
			slog.Warn("Claude Code's lock is no longer the one this process made; left in place", "lock", dir.path)
			continue
		}
		dir.remove()
	}
}

func (d *claudeCodeLockDir) ours() bool {
	info, err := os.Stat(d.path)
	return err == nil && os.SameFile(info, d.made) && info.ModTime().Equal(d.mtime)
}

func (d *claudeCodeLockDir) remove() {
	if err := os.Remove(d.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("Claude Code's lock could not be removed; it goes stale", "lock", d.path, "error", fsutil.WithoutPath(err))
	}
}

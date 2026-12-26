package claude

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// PATCHES §129: a Claude Code running on a profile's config directory and
// subrouter never both rotate one chain. These tests stand in for Claude Code
// with its lock directories as its 2.1.332 build makes them, and count what
// reaches the token endpoint.

// fakeClaudeCode holds Claude Code's refresh lock on a config directory the
// way a live Claude Code does: both directories made, the main one's mtime
// touched while held.
type fakeClaudeCode struct {
	t            *testing.T
	main, legacy string
	stop, done   chan struct{}
	once         sync.Once
}

func startFakeClaudeCode(t *testing.T, configDir string) *fakeClaudeCode {
	t.Helper()
	main, legacy := claudeCodeLockPathsAsClaudeCodeNamesThem(t, configDir)
	for _, dir := range []string{main, legacy} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatalf("fake Claude Code could not take %s: %v", dir, err)
		}
	}
	f := &fakeClaudeCode{t: t, main: main, legacy: legacy, stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(f.done)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-f.stop:
				return
			case now := <-ticker.C:
				_ = os.Chtimes(main, now, now)
				_ = os.Chtimes(legacy, now, now)
			}
		}
	}()
	t.Cleanup(f.release)
	return f
}

// writeLogin writes the login the way Claude Code does: whole, by rename.
func writeLogin(t *testing.T, configDir, body string) {
	t.Helper()
	tmp := filepath.Join(configDir, ".credentials.json.tmp")
	if err := os.WriteFile(tmp, []byte(body), 0o600); err != nil {
		t.Error(err)
		return
	}
	if err := os.Rename(tmp, filepath.Join(configDir, ".credentials.json")); err != nil {
		t.Error(err)
	}
}

// finishAfter is Claude Code's refresh ending: after d it writes body as the
// login and releases its lock. The test waits for it before cleaning up.
func (f *fakeClaudeCode) finishAfter(d time.Duration, configDir, body string) {
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		time.Sleep(d)
		writeLogin(f.t, configDir, body)
		f.release()
	}()
	f.t.Cleanup(func() { <-finished })
}

func (f *fakeClaudeCode) release() {
	f.once.Do(func() {
		close(f.stop)
		<-f.done
		_ = os.Remove(f.legacy)
		_ = os.Remove(f.main)
	})
}

// claudeCodeLockPathsAsClaudeCodeNamesThem is where Claude Code 2.1.332 puts
// its two lock directories, measured with strace: inside the config directory,
// and beside its real path. Spelled out here rather than read from the code
// under test.
func claudeCodeLockPathsAsClaudeCodeNamesThem(t *testing.T, configDir string) (main, legacy string) {
	t.Helper()
	real, err := filepath.EvalSymlinks(configDir)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(configDir, ".oauth_refresh.lock"), real + ".lock"
}

// countingEndpoint answers every refresh with a rotation, counts the posts,
// and runs during (when set) while the exchange is in flight.
type countingEndpoint struct {
	posts  atomic.Int32
	during func()
}

func (e *countingEndpoint) client() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		e.posts.Add(1)
		if e.during != nil {
			e.during()
		}
		return &http.Response{
			StatusCode: http.StatusOK, Status: "200 OK",
			Header:  http.Header{"Content-Type": []string{"application/json"}},
			Body:    io.NopCloser(strings.NewReader(`{"access_token":"subrouter-access","refresh_token":"subrouter-refresh","expires_in":28800}`)),
			Request: req,
		}, nil
	})}
}

// dueProfile is a file-backed profile "work" whose access token expires in
// thirty seconds, inside subrouter's refresh window.
func dueProfile(t *testing.T) (Store, Profile, string) {
	t.Helper()
	swapKeychain(t, newFakeKeychain())
	store := Store{Dir: filepath.Join(t.TempDir(), ".subrouter", "codex")}
	if err := os.MkdirAll(store.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.ImportProfileCredential("work", CredentialInfo{
		AccessToken: "old-access", RefreshToken: "old-refresh", ExpiresAt: time.Now().Add(30 * time.Second).UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	profile, _ := store.FindProfile("work")
	return store, profile, store.ClaudeConfigDir("work")
}

func readLogin(t *testing.T, configDir string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(configDir, ".credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func assertNoLockLeft(t *testing.T, configDir string) {
	t.Helper()
	main, legacy := claudeCodeLockPathsAsClaudeCodeNamesThem(t, configDir)
	for _, dir := range []string{main, legacy} {
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is left behind (%v)", filepath.Base(dir), err)
		}
	}
}

// Claude Code is refreshing when subrouter's refresh comes due: subrouter
// waits for its lock, then serves the login Claude Code wrote, and the token
// endpoint hears nothing from subrouter.
func TestARefreshWaitsForClaudeCodeAndAdoptsWhatItWrote(t *testing.T) {
	store, profile, configDir := dueProfile(t)
	const hold = 400 * time.Millisecond
	startFakeClaudeCode(t, configDir).finishAfter(hold, configDir, `{"claudeAiOauth":{"accessToken":"cc-access","refreshToken":"cc-refresh","expiresAt":`+
		millis(time.Now().Add(8*time.Hour))+`,"scopes":["user:inference"],"subscriptionType":"max","refreshTokenExpiresAt":1}}`)
	endpoint := &countingEndpoint{}
	started := time.Now()
	account, refreshed, err := store.RefreshCredentialIfExpired(context.Background(), endpoint.client(), profile)
	if err != nil {
		t.Fatalf("refresh while Claude Code held its lock: %v", err)
	}
	if waited := time.Since(started); waited < hold {
		t.Fatalf("returned after %s, before Claude Code released its lock (%s)", waited, hold)
	}
	if n := endpoint.posts.Load(); n != 0 {
		t.Fatalf("subrouter posted %d refreshes; Claude Code had already rotated the chain", n)
	}
	if account.Token != "cc-access" || refreshed {
		t.Fatalf("served %q (refreshed %v), want Claude Code's cc-access adopted", account.Token, refreshed)
	}
	if !strings.Contains(readLogin(t, configDir), "cc-refresh") {
		t.Fatal("Claude Code's login was overwritten")
	}
	assertNoLockLeft(t, configDir)
}

// A lock whose holder stopped touching it over a minute ago is stale, as
// proper-lockfile reads it: taken over, and the refresh goes ahead at once.
func TestAStaleClaudeCodeLockIsTakenOver(t *testing.T) {
	store, profile, configDir := dueProfile(t)
	main, legacy := claudeCodeLockPathsAsClaudeCodeNamesThem(t, configDir)
	old := time.Now().Add(-2 * time.Minute)
	for _, dir := range []string{main, legacy} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
	}
	endpoint := &countingEndpoint{}
	started := time.Now()
	account, refreshed, err := store.RefreshCredentialIfExpired(context.Background(), endpoint.client(), profile)
	if err != nil {
		t.Fatalf("refresh over a stale lock: %v", err)
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Fatalf("took %s; a stale lock is not waited for", took)
	}
	if n := endpoint.posts.Load(); n != 1 || !refreshed || account.Token != "subrouter-access" {
		t.Fatalf("posts %d, refreshed %v, token %q: want one refresh over the stale lock", n, refreshed, account.Token)
	}
	assertNoLockLeft(t, configDir)
}

// A live Claude Code that keeps its lock fresh holds subrouter off for the
// whole wait: the refresh is given up with no verdict, and nothing is posted.
func TestALiveClaudeCodeLockIsWaitedForAndNeverBroken(t *testing.T) {
	store, profile, configDir := dueProfile(t)
	previous := claudeCodeLockWait
	claudeCodeLockWait = 300 * time.Millisecond
	t.Cleanup(func() { claudeCodeLockWait = previous })
	cc := startFakeClaudeCode(t, configDir)
	endpoint := &countingEndpoint{}
	_, _, err := store.RefreshCredentialIfExpired(context.Background(), endpoint.client(), profile)
	if !errors.Is(err, ErrCredentialUnchecked) {
		t.Fatalf("refresh under a live Claude Code lock: %v, want ErrCredentialUnchecked (no verdict)", err)
	}
	if n := endpoint.posts.Load(); n != 0 {
		t.Fatalf("posted %d refreshes without Claude Code's lock", n)
	}
	for _, dir := range []string{cc.main, cc.legacy} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("Claude Code's %s was broken: %v", filepath.Base(dir), err)
		}
	}
}

// waitForLockTouch waits for the holder of the lock directory dir to give it a
// fresh mtime. The holder does so every 50 ms in these tests, and a busy
// machine can stall it for much longer.
func waitForLockTouch(t *testing.T, dir string) {
	t.Helper()
	before, err := os.Stat(dir)
	if err != nil {
		t.Errorf("%s is not held: %v", filepath.Base(dir), err)
		return
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if now, err := os.Stat(dir); err == nil && now.ModTime().After(before.ModTime()) {
			return
		}
	}
	t.Errorf("%s was not touched while it was held", filepath.Base(dir))
}

// While subrouter holds the lock across a slow exchange it keeps both
// directories' mtimes fresh, so Claude Code never reads it as stale.
func TestSubrouterTouchesClaudeCodesLockWhileItRefreshes(t *testing.T) {
	store, profile, configDir := dueProfile(t)
	previous := claudeCodeLockTouch
	claudeCodeLockTouch = 50 * time.Millisecond
	t.Cleanup(func() { claudeCodeLockTouch = previous })
	main, legacy := claudeCodeLockPathsAsClaudeCodeNamesThem(t, configDir)
	endpoint := &countingEndpoint{during: func() {
		for _, dir := range []string{main, legacy} {
			waitForLockTouch(t, dir)
		}
	}}
	if _, _, err := store.RefreshCredentialIfExpired(context.Background(), endpoint.client(), profile); err != nil {
		t.Fatal(err)
	}
	if n := endpoint.posts.Load(); n != 1 {
		t.Fatalf("the refresh made %d exchanges, want 1", n)
	}
	assertNoLockLeft(t, configDir)
}

// Claude Code took the lock over while subrouter's exchange was in flight
// (subrouter stalled past the stale threshold): subrouter leaves Claude
// Code's directory in place when it finishes.
func TestARefreshLeavesALockClaudeCodeTookOver(t *testing.T) {
	store, profile, configDir := dueProfile(t)
	main, _ := claudeCodeLockPathsAsClaudeCodeNamesThem(t, configDir)
	endpoint := &countingEndpoint{during: func() {
		if err := os.Remove(main); err != nil {
			t.Errorf("take over: %v", err)
		}
		if err := os.Mkdir(main, 0o755); err != nil {
			t.Errorf("take over: %v", err)
		}
	}}
	if _, _, err := store.RefreshCredentialIfExpired(context.Background(), endpoint.client(), profile); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(main); err != nil {
		t.Fatalf("subrouter removed the lock Claude Code had taken over: %v", err)
	}
}

// A lock lost before the exchange (taken over while subrouter waited, here
// between the re-read and the post) means nothing is posted.
func TestNoRefreshIsPostedWithoutClaudeCodesLock(t *testing.T) {
	store, profile, configDir := dueProfile(t)
	main, _ := claudeCodeLockPathsAsClaudeCodeNamesThem(t, configDir)
	endpoint := &countingEndpoint{}
	swapKeychain(t, &takeoverKeychain{newFakeKeychain(), func() {
		if err := errors.Join(os.Remove(main), os.Mkdir(main, 0o755)); err != nil {
			t.Error(err)
		}
	}})
	_, _, err := store.RefreshCredentialIfExpired(context.Background(), endpoint.client(), profile)
	if !errors.Is(err, ErrCredentialUnchecked) {
		t.Fatalf("refresh after its lock was taken over: %v, want ErrCredentialUnchecked", err)
	}
	if n := endpoint.posts.Load(); n != 0 {
		t.Fatalf("posted %d refreshes after losing Claude Code's lock", n)
	}
	if !strings.Contains(readLogin(t, configDir), "old-refresh") {
		t.Fatal("the login changed")
	}
}

// takeoverKeychain has Claude Code take its lock over while the store waits for
// the Keychain, which is between the lock and the post.
type takeoverKeychain struct {
	*fakeKeychain
	takeover func()
}

func (k *takeoverKeychain) read(ctx context.Context, service, account string) ([]byte, bool, error) {
	k.takeover()
	return k.fakeKeychain.read(ctx, service, account)
}

// An operator's forced refresh that waited for Claude Code adopts the login
// Claude Code wrote meanwhile instead of rotating it again.
func TestAForcedRefreshAdoptsALoginClaudeCodeRotatedWhileItWaited(t *testing.T) {
	store, profile, configDir := dueProfile(t)
	// Fresh for hours: only the force makes this a refresh.
	if err := store.ImportProfileCredential("work", CredentialInfo{
		AccessToken: "old-access", RefreshToken: "old-refresh", ExpiresAt: time.Now().Add(4 * time.Hour).UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	profile, _ = store.FindProfile("work")
	startFakeClaudeCode(t, configDir).finishAfter(200*time.Millisecond, configDir,
		`{"claudeAiOauth":{"accessToken":"cc-access","refreshToken":"cc-refresh","expiresAt":`+millis(time.Now().Add(8*time.Hour))+`}}`)
	endpoint := &countingEndpoint{}
	account, refreshed, err := store.ForceRefreshCredential(context.Background(), endpoint.client(), profile)
	if err != nil {
		t.Fatal(err)
	}
	if n := endpoint.posts.Load(); n != 0 || refreshed || account.Token != "cc-access" {
		t.Fatalf("posts %d, refreshed %v, token %q: want Claude Code's rotation adopted with no post", n, refreshed, account.Token)
	}
	// With nothing rotated meanwhile, the force still refreshes.
	account, refreshed, err = store.ForceRefreshCredential(context.Background(), endpoint.client(), profile)
	if err != nil || endpoint.posts.Load() != 1 || !refreshed || account.Token != "subrouter-access" {
		t.Fatalf("a force with nothing rotated: %v, posts %d, refreshed %v, token %q", err, endpoint.posts.Load(), refreshed, account.Token)
	}
}

// A move holds Claude Code's lock for as long as it holds the chain, touched,
// so a Claude Code on the profile cannot rotate it mid-move.
func TestAMoveHoldsClaudeCodesLock(t *testing.T) {
	store, _, configDir := dueProfile(t)
	previous := claudeCodeLockTouch
	claudeCodeLockTouch = 50 * time.Millisecond
	t.Cleanup(func() { claudeCodeLockTouch = previous })
	main, legacy := claudeCodeLockPathsAsClaudeCodeNamesThem(t, configDir)
	err := store.HoldProfileRefresh(context.Background(), "work", func() error {
		for _, dir := range []string{main, legacy} {
			if err := os.Mkdir(dir, 0o755); !errors.Is(err, os.ErrExist) {
				t.Errorf("Claude Code's mkdir of %s during the hold: %v, want it held", filepath.Base(dir), err)
			}
		}
		waitForLockTouch(t, main)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	assertNoLockLeft(t, configDir)
}

// A marked profile (§123) is refused at once, before Claude Code's lock, so a
// Claude Code holding it does not delay the refusal.
func TestAMarkedProfileIsRefusedWithoutWaitingForClaudeCode(t *testing.T) {
	store, profile, configDir := dueProfile(t)
	if err := store.MarkProfileMoving("work", "box", ""); err != nil {
		t.Fatal(err)
	}
	startFakeClaudeCode(t, configDir)
	endpoint := &countingEndpoint{}
	started := time.Now()
	if _, _, err := store.ForceRefreshCredential(context.Background(), endpoint.client(), profile); !errors.Is(err, ErrProfileMoving) {
		t.Fatalf("forced refresh of a marked profile: %v, want ErrProfileMoving", err)
	}
	if took := time.Since(started); took > time.Second || endpoint.posts.Load() != 0 {
		t.Fatalf("took %s and posted %d refreshes", took, endpoint.posts.Load())
	}
}

// Claude Code is in the middle of a write to its store (recording the plan,
// say: read, compare the refresh token, write) when subrouter's rotation comes
// back. The rotation lands after Claude Code's write, never between its read
// and its write, where Claude Code would write the spent refresh token back.
func TestARotationWaitsForClaudeCodesStoreWrite(t *testing.T) {
	store, profile, configDir := dueProfile(t)
	storeLock := filepath.Join(configDir, ".storage-write.lock")
	var loginWhileHeld []byte
	var releasedAt time.Time
	finished := make(chan struct{})
	endpoint := &countingEndpoint{during: func() {
		if err := os.Mkdir(storeLock, 0o755); err != nil {
			t.Errorf("fake Claude Code could not take its store lock: %v", err)
			close(finished)
			return
		}
		go func() {
			defer close(finished)
			time.Sleep(300 * time.Millisecond)
			loginWhileHeld, _ = os.ReadFile(filepath.Join(configDir, ".credentials.json"))
			releasedAt = time.Now()
			_ = os.Remove(storeLock)
		}()
	}}
	_, refreshed, err := store.RefreshCredentialIfExpired(context.Background(), endpoint.client(), profile)
	returnedAt := time.Now()
	if err != nil || !refreshed {
		t.Fatalf("refresh: %v (refreshed %v)", err, refreshed)
	}
	<-finished
	if !strings.Contains(string(loginWhileHeld), "old-refresh") {
		t.Fatalf("the rotation was written while Claude Code held its store lock:\n%s", loginWhileHeld)
	}
	if returnedAt.Before(releasedAt) {
		t.Fatal("the refresh returned before Claude Code's store write ended")
	}
	if !strings.Contains(readLogin(t, configDir), "subrouter-refresh") {
		t.Fatal("the rotation is not in the store after Claude Code's write")
	}
}

// storeLockKeychain looks for Claude Code's store lock whenever an item is
// deleted.
type storeLockKeychain struct {
	*fakeKeychain
	storeLock string
	free      bool
}

func (k *storeLockKeychain) delete(ctx context.Context, service, account string) error {
	if err := os.Mkdir(k.storeLock, 0o755); !errors.Is(err, os.ErrExist) {
		k.free = true
		_ = os.Remove(k.storeLock)
	}
	return k.fakeKeychain.delete(ctx, service, account)
}

// The other way round: Claude Code must not read the old login while the
// renewed one is on its way into the store, or it writes the spent one back.
func TestClaudeCodesStoreIsHeldUntilARotationIsWritten(t *testing.T) {
	store, profile, configDir := dueProfile(t)
	keychain := &storeLockKeychain{fakeKeychain: newFakeKeychain(), storeLock: filepath.Join(configDir, ".storage-write.lock")}
	swapKeychain(t, keychain)
	held := func(when string) {
		t.Helper()
		if len(keychain.deletes) == 0 {
			t.Fatalf("fixture: nothing looked for the lock during %s", when)
		}
		if keychain.free {
			t.Fatalf("Claude Code could take its store lock during %s", when)
		}
		assertNoLockLeft(t, configDir)
		keychain.deletes = nil
	}
	if _, refreshed, err := store.RefreshCredentialIfExpired(context.Background(), (&countingEndpoint{}).client(), profile); err != nil || !refreshed {
		t.Fatalf("refresh: %v (refreshed %v)", err, refreshed)
	}
	held("a renewal")
	if err := os.Remove(filepath.Join(configDir, ".credentials.json")); err != nil {
		t.Fatal(err)
	}
	keychain.items[keychainItemKey{wantKeychainService(configDir), currentUsername(t)}] = credentialJSON(t, "item-access", "item-refresh", time.Now().Add(time.Hour))
	if account, _, err := store.RefreshCredentialIfExpired(context.Background(), (&countingEndpoint{}).client(), profile); err != nil || account.Token != "item-access" {
		t.Fatalf("a turn on the item: %q (%v)", account.Token, err)
	}
	held("the way of an item into the file")
	if err := store.ImportProfileCredential("work", CredentialInfo{AccessToken: "new", RefreshToken: "new"}); err != nil {
		t.Fatal(err)
	}
	held("a sign-in")
}

// claudeCodeClearedLogin is what Claude Code leaves in the store when the
// provider refuses its refresh token (invalid_grant), measured live: both
// tokens emptied, no expiry, the rest kept.
const claudeCodeClearedLogin = `{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0,"scopes":["user:inference","user:profile"],"subscriptionType":"max","rateLimitTier":"default_claude_max_20x"}}`

// A login Claude Code cleared is a login that needs signing in again: no
// refresh, no write over it, the account not listed, and the error and the log
// say why. The error keeps "has no access token", the phrase the proxy reads
// as an account that cannot serve.
func TestALoginClaudeCodeClearedNeedsANewLoginAndIsLeftAlone(t *testing.T) {
	for _, when := range []string{"already cleared", "cleared while subrouter waited for the lock"} {
		t.Run(when, func(t *testing.T) {
			store, profile, configDir := dueProfile(t)
			log := captureLog(t)
			if when == "already cleared" {
				writeLogin(t, configDir, claudeCodeClearedLogin)
			} else {
				startFakeClaudeCode(t, configDir).finishAfter(200*time.Millisecond, configDir, claudeCodeClearedLogin)
			}
			endpoint := &countingEndpoint{}
			_, _, err := store.RefreshCredentialIfExpired(context.Background(), endpoint.client(), profile)
			if err == nil || !strings.Contains(err.Error(), "has no access token") || !strings.Contains(err.Error(), "needs a new login") {
				t.Fatalf("refresh of a cleared login: %v, want a no-access-token refusal that says it needs a new login", err)
			}
			if _, _, err := store.ForceRefreshCredential(context.Background(), endpoint.client(), profile); err == nil {
				t.Fatal("a forced refresh of a cleared login succeeded")
			}
			if n := endpoint.posts.Load(); n != 0 {
				t.Fatalf("posted %d refreshes for a cleared login", n)
			}
			if got := readLogin(t, configDir); got != claudeCodeClearedLogin {
				t.Fatalf("the cleared login was rewritten:\n%s", got)
			}
			if listed, err := store.ListAccountsKeeping(context.Background(), func(string) (accounts.Account, bool) { return accounts.Account{}, false }); err != nil || len(listed) != 0 {
				t.Fatalf("a cleared login is listed to serve: %v, %v", listed, err)
			}
			if !strings.Contains(log.String(), "needs a new login") || !strings.Contains(log.String(), "profile=work") {
				t.Fatalf("no log line says why:\n%s", log.String())
			}
			assertNoLockLeft(t, configDir)
		})
	}
}

func millis(at time.Time) string {
	return strconv.FormatInt(at.UnixMilli(), 10)
}

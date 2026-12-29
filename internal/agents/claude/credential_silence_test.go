package claude

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/fsutil"
)

// The benefit of the doubt ErrCredentialUnchecked gives a store that did not
// answer is bounded (ErrCredentialUnavailable). Before the bound, a store that
// can NEVER answer was transient forever: every turn on the account was a 502,
// its seed was carried, new sessions were still placed on it, and nothing but
// a Warn line said so.

// credentialsFileThatDoesNotAnswer replaces path with a symlink to a Unix
// socket. open(2) on a socket fails -- ENXIO on Linux, EOPNOTSUPP on darwin --
// with an errno outside the refused set: the portable stand-in for EIO or
// EMFILE on a loaded host, a file that fails without saying anything lasting
// about itself. (A directory, the old stand-in, is a refusal: EISDIR.)
func credentialsFileThatDoesNotAnswer(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a Unix socket node behind a symlink")
	}
	dir, err := os.MkdirTemp("", "srsock")
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = listener.Close()
		_ = os.RemoveAll(dir)
	})
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(socket, path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(path); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stand-in reads as %v, want a failure that is not absence", err)
	}
}

// freshCredentialSilence empties the process-wide streak table for the test
// and again after it. Streak keys are instance paths, unique per test, but a
// mutation that collapses the key (one streak for every profile) used to be
// caught only by streaks leaking from one test into the next -- each test run
// alone passed. With every test starting from an empty table, the per-profile
// key is pinned by TestSilenceStreakIsPerProfile alone, as it should be.
func freshCredentialSilence(t *testing.T) {
	t.Helper()
	reset := func() {
		credentialSilence.Lock()
		credentialSilence.streaks = map[string]*credentialSilenceStreak{}
		credentialSilence.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

// withSilenceClock drives observeCredentialRead's clock, from an empty streak
// table (freshCredentialSilence).
func withSilenceClock(t *testing.T, start time.Time) *time.Time {
	t.Helper()
	freshCredentialSilence(t)
	now := start
	previous := credentialSilenceNow
	credentialSilenceNow = func() time.Time { return now }
	t.Cleanup(func() { credentialSilenceNow = previous })
	return &now
}

// How long a keychain may leave a login unread before the account counts as one
// without a login, which moves every session on it. A read that was refused (a
// locked keychain: exit 36) counts to a quarter hour, and takes the account out of
// new sessions at once. One that hung, or that never ran, says as much of a loaded
// Mac as of the keychain, so it has an hour and takes nothing out. One that the
// caller cut counts for nothing. Each failure has to follow the one before within
// credentialSilenceMaxGap, and an answer ends it all.
func TestACredentialStoreThatStaysSilentBecomesAVerdict(t *testing.T) {
	type step struct {
		at      time.Duration
		failure error // nil: it answers
		want    string
	}
	const steers, waits, verdict = "unread, and no new sessions", "unread", "no login"
	refused := errors.New("exit status 36")
	hung := fmt.Errorf("%w within %s (signal: killed)", errSecurityReadHung, 5*time.Second)
	neverRan := securityReadFailure(context.Background(), context.Background(), &fs.PathError{Op: "fork/exec", Path: "/usr/bin/security", Err: syscall.EAGAIN})
	cut := errors.Join(errors.New("security find-generic-password"), context.DeadlineExceeded, errors.New("signal: killed"))
	const m = time.Minute
	gap := credentialSilenceMaxGap
	every := func(failure error, want string, minutes ...time.Duration) (steps []step) {
		for _, at := range minutes {
			steps = append(steps, step{at * m, failure, want})
		}
		return steps
	}
	anHour := func(failure error) []step {
		return append(every(failure, waits, 0, 10, 20, 30, 40, 50), step{time.Hour - time.Second, failure, waits}, step{time.Hour, failure, verdict})
	}
	apart := func(hole time.Duration) []step {
		return []step{{0, refused, steers}, {hole, refused, steers}, {hole + time.Second, refused, steers}, {hole + 10*m, refused, steers}, {hole + 15*m, refused, verdict}}
	}
	for name, steps := range map[string][]step{
		"refused, then an answer":            append(every(refused, steers, 0, 4, 8, 12, 14), step{15 * m, refused, verdict}, step{16 * m, nil, ""}, step{17 * m, refused, steers}),
		"refused at each sweep":              {{0, refused, steers}, {10 * m, refused, steers}, {20 * m, refused, verdict}},
		"refused, each at the longest gap":   {{0, refused, steers}, {gap, refused, steers}, {2 * gap, refused, verdict}},
		"refused, too far apart":             apart(gap + time.Second),
		"refused, twenty minutes apart":      apart(20 * m),
		"refused, a night apart":             apart(8 * time.Hour),
		"hung":                               anHour(hung),
		"never ran":                          anHour(neverRan),
		"cut for two hours, then refused":    append(every(cut, waits, 0, 10, 20, 30, 40, 50, 60, 70, 80, 90, 100, 110), step{120 * m, refused, steers}),
		"a cut among refusals ends nothing":  {{0, refused, steers}, {5 * m, refused, steers}, {7 * m, cut, steers}, {10 * m, refused, steers}, {15 * m, refused, verdict}},
		"a cut between two bridges nothing":  {{0, refused, steers}, {gap - m, cut, steers}, {gap + m, refused, steers}, {15 * m, refused, steers}},
		"hung, then refused, by the hour":    append(every(hung, waits, 0, 10, 20, 30, 40, 50), step{50 * m, refused, steers}, step{55 * m, refused, steers}, step{time.Hour, hung, verdict}),
		"hung, then refused, by the quarter": append(every(hung, waits, 0, 10), step{20 * m, refused, steers}, step{25 * m, refused, steers}, step{34 * m, refused, steers}, step{35 * m, refused, verdict}),
	} {
		t.Run(name, func(t *testing.T) {
			kc := &cutKeychain{fakeKeychain: newFakeKeychain(), failFor: map[string]bool{}}
			swapKeychain(t, kc)
			login := credentialJSON(t, "live-access", "live-refresh", time.Now().Add(24*time.Hour))
			store, profile := keychainOnlyProfile(t, kc, "work", login)
			dir := store.ClaudeConfigDir("work")
			// Another account, whose keychain item answers all the while.
			if _, err := store.CreateProfile("other"); err != nil {
				t.Fatal(err)
			}
			if err := kc.write(context.Background(), wantKeychainService(store.ClaudeConfigDir("other")), currentUsername(t), login); err != nil {
				t.Fatal(err)
			}
			t0 := time.Now()
			now := withSilenceClock(t, t0)
			for _, step := range steps {
				*now = t0.Add(step.at)
				kc.mu.Lock()
				kc.failFor[wantKeychainService(dir)], kc.cut = step.failure != nil, step.failure
				kc.mu.Unlock()
				if held, err := store.ReadCredential(context.Background(), store.ClaudeConfigDir("other")); err != nil || held == nil {
					t.Fatalf("at %s the other account: %v", step.at, err)
				}
				held, err := store.ReadCredential(context.Background(), dir)
				got := ""
				switch {
				case errors.Is(err, ErrCredentialUnavailable) && !errors.Is(err, ErrCredentialUnchecked):
					got = verdict
				case errors.Is(err, ErrCredentialUnchecked) && CredentialStoreNotAnswering(dir):
					got = steers
				case errors.Is(err, ErrCredentialUnchecked):
					got = waits
				}
				if got != step.want || (held != nil) != (step.failure == nil) {
					t.Fatalf("at %s: %q (%v), want %q", step.at, got, err, step.want)
				}
				if got != verdict {
					continue
				}
				// As a turn asks. The status looks for "no access token", and a
				// verdict that reads as a cut would be taken for one.
				_, _, err = store.RefreshCredentialIfExpired(context.Background(), nil, profile)
				if !errors.Is(err, ErrCredentialUnavailable) || !strings.Contains(err.Error(), "no access token") ||
					strings.Contains(err.Error(), "not checked") || strings.Contains(err.Error(), context.DeadlineExceeded.Error()) {
					t.Fatalf("a turn at %s: %v, want the verdict", step.at, err)
				}
			}
		})
	}
}

// A credentials file the file system refuses, and will refuse on every retry,
// is an answer: the account cannot serve until someone fixes the file. On the
// box a root-run write once left a root-owned 0600 file. It is a verdict at
// once, not fifteen minutes of 502s, and a keychain copy beside it is still not
// consulted.
func TestACredentialsFileTheFileSystemRefusesIsAVerdict(t *testing.T) {
	kc := newFakeKeychain()
	swapKeychain(t, kc)
	store, profile := keychainOnlyProfile(t, kc, "work", credentialJSON(t, "keychain-access", "keychain-refresh", time.Now().Add(time.Hour)))
	if err := os.Mkdir(filepath.Join(store.ClaudeConfigDir(profile.Name), ".credentials.json"), 0o700); err != nil { // EISDIR
		t.Fatal(err)
	}
	_, _, err := store.RefreshCredentialIfExpired(context.Background(), nil, profile)
	if !errors.Is(err, ErrCredentialUnavailable) || errors.Is(err, ErrCredentialUnchecked) || !strings.Contains(err.Error(), "no access token") {
		t.Fatalf("refresh over a refused credentials file: %v, want the verdict", err)
	}
}

// The renewed login is the only live one, so it is kept whatever a second look at
// the old one says: that the file is refused (a write by root, 0600), or nothing in
// time.
func TestARenewalIsKeptWhenTheOldLoginCannotBeReadAgain(t *testing.T) {
	expired := credentialJSON(t, "expired-access", "about-to-be-spent", time.Now().Add(-time.Hour))
	for _, inFile := range []bool{false, true} {
		if inFile && (runtime.GOOS == "windows" || os.Geteuid() == 0) {
			continue // root reads a file of mode 0000
		}
		kc := &cutKeychain{fakeKeychain: newFakeKeychain(), cut: errors.Join(errors.New("security find-generic-password"), context.DeadlineExceeded)}
		swapKeychain(t, kc)
		store, profile := keychainOnlyProfile(t, kc, "work", expired)
		path := loginPath(store.ClaudeConfigDir(profile.Name))
		if inFile {
			if err := os.WriteFile(path, expired, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			response, err := (&slowRefreshTransport{}).RoundTrip(req)
			kc.failEveryRead()
			if inFile {
				err = errors.Join(err, os.Chmod(path, 0))
			}
			return response, err
		})}
		account, renewed, err := store.RefreshCredentialIfExpired(context.Background(), client, profile)
		if err != nil || !renewed || account.Token != "minted-access" {
			t.Fatalf("in a file %v: the account serves with %q (%v, %v)", inFile, account.Token, renewed, err)
		}
		if body, err := os.ReadFile(path); err != nil || !strings.Contains(string(body), "minted-refresh") {
			t.Errorf("in a file %v: the file holds %q (%v), want the renewed login", inFile, body, err)
		}
	}
}

// A lock that cannot be taken is no answer about the login: it used to drop the
// account at the reload, which moves every session on it (ENFILE, 2026-09-06
// 02:45). A lock the file system refuses is a verdict, and a wait for one ends
// with its caller. Reading a login takes none.
func TestALockThatCannotBeTakenIsNoAnswer(t *testing.T) {
	setup := func(t *testing.T) (Store, Profile, string) {
		kc := newFakeKeychain()
		swapKeychain(t, kc)
		store, profile := keychainOnlyProfile(t, kc, "work", credentialJSON(t, "due-access", "live-refresh", time.Now().Add(-time.Hour)))
		return store, profile, profileRefreshLockPath(store.ClaudeConfigDir(profile.Name))
	}
	store, profile, lock := setup(t)
	credentialsFileThatDoesNotAnswer(t, lock)
	if _, _, err := store.RefreshCredentialIfExpired(context.Background(), nil, profile); !errors.Is(err, ErrCredentialUnchecked) || errors.Is(err, ErrCredentialUnavailable) {
		t.Errorf("the lock does not answer: %v, want unchecked", err)
	}
	if listed, err := store.ListAccounts(context.Background()); err != nil || len(listed) != 1 {
		t.Errorf("the lock does not answer at a reload: %+v (%v), want the account kept", listed, err)
	}

	store, profile, lock = setup(t)
	held, err := fsutil.LockFile(context.Background(), lock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := store.RefreshCredentialIfExpired(ctx, nil, profile); !errors.Is(err, ErrCredentialUnchecked) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a wait cut by the caller: %v, want an unchecked cut", err)
	}
	held.Close()

	if err := errors.Join(os.RemoveAll(lock), os.MkdirAll(filepath.Join(lock, "kept"), 0o700)); err != nil { // EISDIR
		t.Fatal(err)
	}
	if _, _, err := store.RefreshCredentialIfExpired(context.Background(), nil, profile); !errors.Is(err, ErrCredentialUnavailable) || errors.Is(err, ErrCredentialUnchecked) {
		t.Errorf("a refused lock: %v, want the verdict", err)
	}
}

// CredentialStoreNotAnswering is what the proxy reads to keep NEW sessions off
// a store that is not answering. It holds from the first counted failure --
// long before any verdict -- until a read answers or the silence goes stale
// (credentialSilenceMaxGap), is per profile, and a read a clock cut never
// makes it true: load alone must not shrink the pool new sessions see.
func TestCredentialStoreNotAnsweringFollowsTheStreak(t *testing.T) {
	kc := &cutKeychain{fakeKeychain: newFakeKeychain(), failFor: map[string]bool{}, cut: errors.New("exit status 36")}
	swapKeychain(t, kc)
	store, _ := keychainOnlyProfile(t, kc, "silent",
		credentialJSON(t, "silent-access", "silent-refresh", time.Now().Add(time.Hour)))
	if _, err := store.CreateProfile("other"); err != nil {
		t.Fatal(err)
	}
	if err := kc.write(context.Background(), wantKeychainService(store.ClaudeConfigDir("other")), currentUsername(t),
		credentialJSON(t, "other-access", "other-refresh", time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	silent, other := store.ClaudeConfigDir("silent"), store.ClaudeConfigDir("other")
	t0 := time.Now()
	now := withSilenceClock(t, t0)
	read := func(dir string) {
		t.Helper()
		_, _ = store.ReadCredential(context.Background(), dir)
	}

	read(silent)
	if CredentialStoreNotAnswering(silent) {
		t.Fatal("a store that answered reads as not answering")
	}
	kc.mu.Lock()
	kc.failFor[wantKeychainService(silent)] = true
	kc.cut = errors.Join(errors.New("security find-generic-password"), context.DeadlineExceeded, errors.New("signal: killed"))
	kc.mu.Unlock()
	read(silent)
	if CredentialStoreNotAnswering(silent) {
		t.Fatal("a read a clock cut made the store read as not answering: load alone would shrink the pool")
	}
	kc.mu.Lock()
	kc.cut = errors.New("exit status 36")
	kc.mu.Unlock()
	read(silent)
	if !CredentialStoreNotAnswering(silent) {
		t.Fatal("one read that got no answer: want the store read as not answering at once, before any verdict")
	}
	read(other)
	if CredentialStoreNotAnswering(other) || !CredentialStoreNotAnswering(silent) {
		t.Fatal("the streak is per profile: another profile's answer neither inherits nor ends it")
	}
	*now = t0.Add(credentialSilenceMaxGap + time.Second)
	if CredentialStoreNotAnswering(silent) {
		t.Fatal("a silence older than credentialSilenceMaxGap still steers new sessions away")
	}
	read(silent)
	if !CredentialStoreNotAnswering(silent) {
		t.Fatal("a fresh failure after a stale silence: want not answering again")
	}
	kc.mu.Lock()
	kc.failFor[wantKeychainService(silent)] = false
	kc.mu.Unlock()
	read(silent)
	if CredentialStoreNotAnswering(silent) {
		t.Fatal("the store answered: want it placeable again")
	}
}

package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// A credential read that the store did not answer is not "this profile has no
// access token". On the laptop, 2026-09-27/28, the proxy's 5 s pool budget cut
// `security` reads under load; keychainCredential read every cut as "no
// keychain credential", the refresh reported `has no access token`, and the
// proxy zeroed a healthy account and moved its warm sessions for good. See
// ErrCredentialUnchecked.

// cutKeychain wraps fakeKeychain and fails reads -- of chosen services, or all
// of them once failAll is set -- with the error a vault that did not answer
// returns.
type cutKeychain struct {
	*fakeKeychain
	mu      sync.Mutex
	failAll bool
	failFor map[string]bool
	cut     error
}

func (k *cutKeychain) read(ctx context.Context, service, account string) ([]byte, bool, error) {
	k.mu.Lock()
	fail := k.failAll || k.failFor[service]
	k.mu.Unlock()
	if fail {
		return nil, false, k.cut
	}
	return k.fakeKeychain.read(ctx, service, account)
}

func (k *cutKeychain) failEveryRead() {
	k.mu.Lock()
	k.failAll = true
	k.mu.Unlock()
}

// itemWriter is a fake that Claude Code can put an item into.
type itemWriter interface {
	write(ctx context.Context, service, account string, payload []byte) error
}

func credentialJSON(t *testing.T, access, refresh string, expiresAt time.Time) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{"claudeAiOauth": map[string]any{
		"accessToken": access, "refreshToken": refresh, "expiresAt": expiresAt.UnixMilli(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// The vault failures a loaded Mac actually produces. The first is exactly what
// securityKeychain.read now returns for a read its clock cut; the others are
// the same "nobody answered" without a clock.
var vaultFailures = []struct {
	name     string
	err      error
	deadline bool
}{
	{"cut by the deadline", errors.Join(errors.New("security find-generic-password"), context.DeadlineExceeded, errors.New("signal: killed")), true},
	{"keychain refused", errors.New("exit status 36"), false},
	{"fork failed under load", fmt.Errorf("%w (%v)", errSecurityReadNotRun, "fork/exec /usr/bin/security: resource temporarily unavailable"), false},
}

// keychainOnlyProfile is a profile whose login lies in kc alone.
func keychainOnlyProfile(t *testing.T, kc keychain, name string, credential []byte) (Store, Profile) {
	t.Helper()
	freshCredentialSilence(t)
	store := Store{Dir: filepath.Join(t.TempDir(), ".subrouter", "codex")}
	if _, err := store.CreateProfile(name); err != nil {
		t.Fatal(err)
	}
	profile, ok := store.FindProfile(name)
	if !ok {
		t.Fatalf("profile %q not registered", name)
	}
	if credential != nil {
		if err := kc.(itemWriter).write(context.Background(), wantKeychainService(store.ClaudeConfigDir(profile.Name)), currentUsername(t), credential); err != nil {
			t.Fatal(err)
		}
	}
	return store, profile
}

func TestRefreshReportsAKeychainThatDidNotAnswerAsUncheckedNotAsNoAccessToken(t *testing.T) {
	for _, failure := range vaultFailures {
		t.Run(failure.name, func(t *testing.T) {
			kc := &cutKeychain{fakeKeychain: newFakeKeychain(), cut: failure.err}
			swapKeychain(t, kc)
			store, profile := keychainOnlyProfile(t, kc, "work",
				credentialJSON(t, "live-access", "live-refresh", time.Now().Add(time.Hour)))
			kc.failEveryRead()

			_, _, err := store.RefreshCredentialIfExpired(context.Background(), nil, profile)
			if err == nil {
				t.Fatal("a keychain that did not answer produced a credential")
			}
			if strings.Contains(err.Error(), "no access token") {
				t.Fatalf("a keychain that did not answer was reported as a dead login: %v", err)
			}
			if !errors.Is(err, ErrCredentialUnchecked) {
				t.Fatalf("error does not carry ErrCredentialUnchecked: %v", err)
			}
			if errors.Is(err, context.DeadlineExceeded) != failure.deadline {
				t.Fatalf("errors.Is(DeadlineExceeded) = %v, want %v: %v", !failure.deadline, failure.deadline, err)
			}
		})
	}
}

// The verdict the fix must not blur: a vault that answered "no such item" is
// still a profile with no access token, on a Mac and on a vault-less host.
func TestRefreshStillReportsAGenuinelyMissingCredentialAsNoAccessToken(t *testing.T) {
	for name, kc := range map[string]keychain{
		"keychain has no item": newFakeKeychain(),
		"no vault, no file":    unavailableKeychain{},
	} {
		t.Run(name, func(t *testing.T) {
			swapKeychain(t, kc)
			store, profile := keychainOnlyProfile(t, kc, "work", nil)
			_, _, err := store.RefreshCredentialIfExpired(context.Background(), nil, profile)
			if err == nil || !strings.Contains(err.Error(), `Claude profile "work" has no access token`) {
				t.Fatalf("genuinely missing credential: %v, want has no access token", err)
			}
			if errors.Is(err, ErrCredentialUnchecked) {
				t.Fatalf("a genuine absence was marked unchecked: %v", err)
			}
		})
	}
}

// A `security` that never ran to an answer, with neither clock fired, is not
// the keychain refusing: the keychain was never asked. It could not be started
// (a fork that got EAGAIN or ENOMEM on a Mac out of processes or memory, or a
// tool missing from its path), or a signal nobody here sent ended it (jetsam).
// It is never the vault's answer of absence -- that would give every
// keychain-only profile a dead-login verdict at once -- and it is not a
// refusal either: a refusal starts the quarter hour and takes the account out
// of new placements at once, and a fork that fails for want of processes fails
// for every profile together. It is load, bounded like a hang: unchecked past
// the quarter hour, never CredentialStoreNotAnswering, a verdict only at the
// hour (PATCHES §34.6).
func TestASecurityThatCannotBeRunIsLoadNotARefusal(t *testing.T) {
	for _, run := range []struct {
		name    string
		arrange func(t *testing.T)
		cause   string
	}{
		{"not there", func(t *testing.T) {
			setSecurityTool(t, filepath.Join(t.TempDir(), "no-such-dir", "security"))
		}, "no such file or directory"},
		{"killed by a signal nobody here sent", func(t *testing.T) {
			securityShim(t, "kill -KILL $$")
			answerBeforeTheClock(t)
		}, "signal: killed"},
	} {
		t.Run(run.name, func(t *testing.T) {
			swapKeychain(t, securityKeychain{})
			store, profile := keychainOnlyProfile(t, securityKeychain{}, "work", nil)
			run.arrange(t)
			configDir := store.ClaudeConfigDir(profile.Name)
			t0 := time.Now()
			now := withSilenceClock(t, t0)
			read := func(at time.Duration) error {
				t.Helper()
				*now = t0.Add(at)
				_, _, err := store.RefreshCredentialIfExpired(context.Background(), nil, profile)
				if err == nil {
					t.Fatalf("at %s: a keychain nobody could ask produced a credential", at)
				}
				return err
			}

			err := read(0)
			if strings.Contains(err.Error(), "no access token") || errors.Is(err, ErrCredentialUnavailable) {
				t.Fatalf("a `security` that never ran was read as a dead login: %v", err)
			}
			if !errors.Is(err, ErrCredentialUnchecked) || !errors.Is(err, errSecurityReadNotRun) {
				t.Fatalf("error is not an unchecked read that never ran: %v", err)
			}
			if !strings.Contains(err.Error(), run.cause) {
				t.Fatalf("error does not name the cause %q: %v", run.cause, err)
			}
			// Started by absolute path, a missing tool is ENOENT: the store's
			// own spelling of "no credentials file" must not come through.
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errSecurityReadHung) {
				t.Fatalf("a `security` that never ran was named absence, a cut or a hang: %v", err)
			}
			if CredentialStoreNotAnswering(configDir) {
				t.Fatal("one read that never ran took the account out of new placements")
			}

			// Past the quarter hour, three reads and more: still load.
			for _, at := range []time.Duration{10 * time.Minute, 20 * time.Minute, 30 * time.Minute, 40 * time.Minute, 50 * time.Minute} {
				if err := read(at); !errors.Is(err, ErrCredentialUnchecked) || errors.Is(err, ErrCredentialUnavailable) {
					t.Fatalf("never ran for %s: %v, want still unchecked (load keeps the account until the hour)", at, err)
				}
				if CredentialStoreNotAnswering(configDir) {
					t.Fatalf("never ran for %s: the account was taken out of new placements", at)
				}
			}
			// The hour: a `security` that never once ran to an answer is not load.
			if err := read(time.Hour); !errors.Is(err, ErrCredentialUnavailable) {
				t.Fatalf("an hour with no answer: %v, want the verdict", err)
			}
		})
	}
}

// A fork that got EAGAIN or ENOMEM cannot be staged with a real process, so
// the classification is pinned on the error exec returns for it, and then
// through the store and the silence bound like the real ones above.
func TestAForkThatFailedUnderLoadIsBoundedLikeAHang(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EAGAIN, syscall.ENOMEM} {
		t.Run(errno.Error(), func(t *testing.T) {
			forkErr := &fs.PathError{Op: "fork/exec", Path: "/usr/bin/security", Err: errno}
			classified := securityReadFailure(context.Background(), context.Background(), forkErr)
			if !errors.Is(classified, errSecurityReadNotRun) || errors.Is(classified, errno) {
				t.Fatalf("fork %v = %v, want errSecurityReadNotRun carrying only the text", errno, classified)
			}
			kc := &cutKeychain{fakeKeychain: newFakeKeychain(), cut: classified}
			swapKeychain(t, kc)
			store, _ := keychainOnlyProfile(t, kc, "busy",
				credentialJSON(t, "busy-access", "busy-refresh", time.Now().Add(time.Hour)))
			dir := store.ClaudeConfigDir("busy")
			t0 := time.Now()
			now := withSilenceClock(t, t0)
			kc.failEveryRead()
			for _, at := range []time.Duration{0, 10 * time.Minute, 20 * time.Minute, 30 * time.Minute, 40 * time.Minute, 50 * time.Minute} {
				*now = t0.Add(at)
				_, err := store.ReadCredential(context.Background(), dir)
				if !errors.Is(err, ErrCredentialUnchecked) || errors.Is(err, ErrCredentialUnavailable) {
					t.Fatalf("forks failing for %s: %v, want still unchecked", at, err)
				}
				if CredentialStoreNotAnswering(dir) {
					t.Fatalf("forks failing for %s: the account was taken out of new placements", at)
				}
			}
			*now = t0.Add(time.Hour)
			if _, err := store.ReadCredential(context.Background(), dir); !errors.Is(err, ErrCredentialUnavailable) {
				t.Fatalf("an hour of failed forks: %v, want the verdict", err)
			}
		})
	}
	// The control: a `security` that ran and exited with a status of its own
	// is the keychain refusing, not load.
	securityShim(t, "exit 36")
	answerBeforeTheClock(t)
	_, _, err := securityKeychain{}.read(context.Background(), "svc", "acct")
	if err == nil || errors.Is(err, errSecurityReadNotRun) || errors.Is(err, errSecurityReadHung) || !strings.Contains(err.Error(), "exit status 36") {
		t.Fatalf("security exit 36 = %v, want the refusal itself", err)
	}
}

func setSecurityTool(t *testing.T, tool string) {
	t.Helper()
	previous := securityTool
	securityTool = tool
	t.Cleanup(func() { securityTool = previous })
}

// A .credentials.json that exists but will not read (a socket here; EMFILE or
// EIO on a loaded host) is not absence. On the box -- no vault -- it read as
// `has no access token`; on a Mac it fell through to a keychain copy the
// daemon stopped rotating once the file existed.
func TestACredentialsFileThatWillNotReadIsUncheckedNotAbsent(t *testing.T) {
	for name, withStaleKeychain := range map[string]bool{
		"vault-less host":         false,
		"keychain copy beside it": true,
	} {
		t.Run(name, func(t *testing.T) {
			var kc keychain = unavailableKeychain{}
			if withStaleKeychain {
				kc = newFakeKeychain()
			}
			swapKeychain(t, kc)
			store, profile := keychainOnlyProfile(t, kc, "work", nil)
			configDir := store.ClaudeConfigDir(profile.Name)
			if withStaleKeychain {
				if err := kc.(itemWriter).write(context.Background(), wantKeychainService(configDir), currentUsername(t),
					credentialJSON(t, "keychain-access", "keychain-refresh", time.Now().Add(time.Hour))); err != nil {
					t.Fatal(err)
				}
			}
			credentialsFileThatDoesNotAnswer(t, filepath.Join(configDir, ".credentials.json"))

			credential, err := store.ReadCredential(context.Background(), configDir)
			if credential != nil || !errors.Is(err, ErrCredentialUnchecked) {
				t.Fatalf("unreadable credentials file: credential %v err %v, want unchecked and no credential", credential != nil, err)
			}
			_, _, err = store.RefreshCredentialIfExpired(context.Background(), nil, profile)
			if err == nil || strings.Contains(err.Error(), "no access token") || !errors.Is(err, ErrCredentialUnchecked) {
				t.Fatalf("refresh over an unreadable credentials file: %v", err)
			}
		})
	}
}

// Anthropic rotates the refresh token on use. A re-read cut after the exchange
// used to drop the rotated credential ("no credential on disk, nothing to
// compare"), leaving the profile on a spent token: the next refresh is a real
// invalid_grant, manufactured from a slow `security`.
func TestRefreshPersistsTheRotatedCredentialWhenTheReReadIsUnchecked(t *testing.T) {
	kc := &cutKeychain{fakeKeychain: newFakeKeychain(),
		cut: errors.Join(errors.New("security find-generic-password"), context.DeadlineExceeded, errors.New("signal: killed"))}
	swapKeychain(t, kc)
	store, profile := keychainOnlyProfile(t, kc, "work",
		credentialJSON(t, "expired-access", "about-to-be-spent", time.Now().Add(-time.Hour)))
	path := loginPath(store.ClaudeConfigDir(profile.Name))

	// The provider rotates, and from then on the keychain stops answering.
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		response, err := (&slowRefreshTransport{}).RoundTrip(req)
		kc.failEveryRead()
		return response, err
	})}

	account, didRefresh, err := store.RefreshCredentialIfExpired(context.Background(), client, profile)
	if err != nil {
		t.Fatalf("refresh with a cut re-read: %v (the rotated credential was dropped)", err)
	}
	if !didRefresh || account.Token != "minted-access" {
		t.Fatalf("account token %q didRefresh %v, want the minted credential", account.Token, didRefresh)
	}
	if stored, err := os.ReadFile(path); err != nil || !strings.Contains(string(stored), "minted-refresh") {
		t.Fatalf("the file holds %q (%v), want the rotated refresh token persisted", stored, err)
	}
}

// The daemon's reload must not drop an account whose read was cut: an account
// that vanishes from the pool reads as removed, and every session on it takes a
// fresh pick. A genuinely missing credential still drops, listed before or not.
func TestListAccountsKeepingKeepsAProfileWhoseReadWasUnchecked(t *testing.T) {
	kc := &cutKeychain{fakeKeychain: newFakeKeychain(),
		cut: errors.Join(errors.New("security find-generic-password"), context.DeadlineExceeded, errors.New("signal: killed"))}
	swapKeychain(t, kc)
	store, _ := keychainOnlyProfile(t, kc, "cut", nil)
	if _, err := store.CreateProfile("gone"); err != nil {
		t.Fatal(err)
	}
	kc.failFor = map[string]bool{wantKeychainService(store.ClaudeConfigDir("cut")): true}
	listed, err := store.ListAccountsKeeping(context.Background(), func(id string) (accounts.Account, bool) {
		return accounts.Account{ID: id, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: id + "-access", Source: store.ClaudeConfigDir(id)}, true
	})
	if err != nil || len(listed) != 1 || listed[0].Token != "cut-access" {
		t.Fatalf("listed %+v (%v), want the profile whose read was cut and not the one with no login", listed, err)
	}
}

// securityShim has the store run a `security` that does body.
func securityShim(t *testing.T, body string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the shim is a shell script")
	}
	shim := filepath.Join(t.TempDir(), "security")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	setSecurityTool(t, shim)
}

// The shim tests race two things -- a `security` process and a read clock --
// and each test must decide the winner by construction, never by how fast a
// loaded host happens to start `sh`. A flake here is a race, and the first cut
// of these tests had one: TestAHangingKeychainThatAlsoRefusesGetsTheQuarterHour
// ran its refusing read (`exit 36`) on the 100 ms clock its hangs needed, so
// under CPU contention sh started after the clock fired and the refusal read
// as one more hang -- measured 123 of 200 runs red in Docker at --cpus=0.2
// with eight busy loops in the container, and 0 of 200 with the helpers below.
// Each of them makes one side unable to win:
//
//   - neverAnswers is a `security` that cannot finish on its own: the only
//     thing that ends it is the kill a read clock sends. A read of it is a
//     hang (or a cut) whatever the host's load.
//   - answerBeforeTheClock gives a read that must see the shim's ANSWER an own
//     clock longer than any `go test -timeout`: the answer lands first, or the
//     harness kills the run before the clock could fire -- a timeout the run
//     reports as one, never a hang misread as a pass or a fail.
const securityClockLongerThanAnyTestRun = 24 * time.Hour

// neverAnswers sleeps 2^31-1 seconds, which GNU's and BSD's sleep both take
// (`infinity` they do not).
const neverAnswers = "exec sleep 2147483647"

func answerBeforeTheClock(t *testing.T) {
	t.Helper()
	setSecurityReadTimeout(t, securityClockLongerThanAnyTestRun)
}

func setSecurityReadTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	previous := securityReadTimeout
	securityReadTimeout = d
	t.Cleanup(func() { securityReadTimeout = previous })
}

// securityKeychain itself: a read the CALLER's clock cut must say deadline --
// that is load, and it never counts toward a verdict (observeCredentialRead).
// A read that ran out its OWN clock while the caller was still waiting must
// not: `security` did not answer in five seconds, and a keychain that never
// answers has to reach the hang bound instead of being filed with the load
// cuts forever. exec reports either kill as "signal: killed", which wraps no
// context error, so the read has to consult the clocks itself.
func TestSecurityKeychainReadTellsTheCallersCutFromAHang(t *testing.T) {
	never := neverAnswers
	hang := func(t *testing.T, ctx context.Context) {
		t.Helper()
		securityShim(t, never)
		setSecurityReadTimeout(t, 200*time.Millisecond)
		_, found, err := securityKeychain{}.read(ctx, "svc", "acct")
		if found || err == nil {
			t.Fatalf("read that ran out its own clock: found %v err %v, want an error", found, err)
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			t.Fatalf("read that ran out its own clock, caller still waiting: %v, want no context error (a hang is not a load cut)", err)
		}
		// The proxy's sweepCut and the peers' unmeasured test also match
		// context text, and a verdict carrying it would be published as a cut.
		for _, text := range []string{context.DeadlineExceeded.Error(), context.Canceled.Error()} {
			if strings.Contains(err.Error(), text) {
				t.Fatalf("hang reads %q, which carries %q", err, text)
			}
		}
	}

	t.Run("its own clock, caller with no clock", func(t *testing.T) {
		hang(t, context.Background())
	})
	t.Run("its own clock, the caller's longer clock still running", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), securityClockLongerThanAnyTestRun)
		defer cancel()
		hang(t, ctx)
	})
	t.Run("the caller's clock", func(t *testing.T) {
		securityShim(t, never)
		// The read's own clock must not be able to fire first: with both
		// within reach, a starved runtime could run the child's timer before
		// the parent's and file the caller's cut as a hang.
		setSecurityReadTimeout(t, securityClockLongerThanAnyTestRun)
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_, found, err := securityKeychain{}.read(ctx, "svc", "acct")
		if found || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("read cut by the caller: found %v err %v, want context.DeadlineExceeded", found, err)
		}
	})
	t.Run("item not found is an answer", func(t *testing.T) {
		securityShim(t, "exit 44")
		answerBeforeTheClock(t)
		_, found, err := securityKeychain{}.read(context.Background(), "svc", "acct")
		if found || err != nil {
			t.Fatalf("exit 44: found %v err %v, want absent with no error", found, err)
		}
	})
	t.Run("a refusal is an error, not a deadline", func(t *testing.T) {
		securityShim(t, "exit 36")
		answerBeforeTheClock(t)
		_, found, err := securityKeychain{}.read(context.Background(), "svc", "acct")
		if found || err == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errSecurityReadHung) {
			t.Fatalf("exit 36: found %v err %v, want a plain error: the refusal itself, not a clock", found, err)
		}
	})
}

package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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

// A `security` that never ran to an answer is not the keychain refusing: it could
// not be started (a Mac out of processes), or a signal that nobody here sent ended
// it (jetsam). Its error says neither that there is no login nor that it was
// refused, a cut or a hang, and what counts for it is in the table of
// TestACredentialStoreThatStaysSilentBecomesAVerdict.
func TestASecurityThatCannotBeRunIsLoadNotARefusal(t *testing.T) {
	read := func() error { _, _, err := securityKeychain{}.read(context.Background(), "svc", "acct"); return err }
	for name, tc := range map[string]struct {
		read  func() error
		cause string
		ran   bool
	}{
		"not there": {func() error { setSecurityTool(t, filepath.Join(t.TempDir(), "security")); return read() }, "no such file or directory", false},
		"killed":    {func() error { securityShim(t, "kill -KILL $$"); return read() }, "signal: killed", false},
		"no processes left": {func() error {
			return securityReadFailure(context.Background(), context.Background(), &fs.PathError{Op: "fork/exec", Path: "/usr/bin/security", Err: syscall.EAGAIN})
		}, syscall.EAGAIN.Error(), false},
		"refused": {func() error { securityShim(t, "exit 36"); return read() }, "exit status 36", true},
	} {
		answerBeforeTheClock(t)
		err := tc.read()
		if err == nil || errors.Is(err, errSecurityReadNotRun) == tc.ran || !strings.Contains(err.Error(), tc.cause) ||
			errors.Is(err, fs.ErrNotExist) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errSecurityReadHung) {
			t.Errorf("%s: %v, want its cause %q, and that it ran: %v", name, err, tc.cause, tc.ran)
		}
	}
}

// Until 2026-12-30 sr doctor counted a login as well that lay in a locked Keychain, and called it ok. It names each such login, in
// the time of one question, and none that is in its file, that the Keychain has given or that it does not have.
func TestLoginsInAKeychainThatDoesNotAnswerAreNamed(t *testing.T) {
	store := Store{Dir: filepath.Join(t.TempDir(), ".subrouter", "codex")}
	for _, name := range []string{"home", "in-a-file", "work"} {
		if _, err := store.CreateProfile(name); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.ImportProfileCredential("in-a-file", CredentialInfo{AccessToken: "a", RefreshToken: "r", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	swapKeychain(t, securityKeychain{})
	both, asked := []string{"home", "work"}, t.TempDir()
	for name, tc := range map[string]struct {
		does string
		want []string
	}{
		"waits for its password": {neverAnswers, both},
		"is locked":              {`: > "` + asked + `/$$"; until [ "$(ls "` + asked + `" | wc -l)" -ge 2 ]; do sleep 0.05; done; exit 36`, both}, // once both have asked
		"has none":               {"exit 44", nil},
		"gives them":             {`echo '{"claudeAiOauth":{"accessToken":"a","refreshToken":"r"}}'`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			securityShim(t, tc.does)
			answerBeforeTheClock(t)
			if tc.does == neverAnswers {
				setSecurityReadTimeout(t, 200*time.Millisecond)
			}
			if got := store.InSilentKeychain(t.Context()); !slices.Equal(got, tc.want) {
				t.Errorf("it names %v, want %v", got, tc.want)
			}
		})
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

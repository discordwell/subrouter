package claude

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// loginWorld is one login of one folder, a provider that takes each refresh
// token once, a Mac's Keychain, and Claude Code as it was seen to treat both on
// 2026-12-24 (2.1.357).
type loginWorld struct {
	*fakeKeychain
	t      *testing.T
	store  Store
	mu     sync.Mutex
	given  int
	live   map[string]bool
	posts  int       // refresh tokens that came
	spent  int       // of those, the ones that had come before
	during func()    // once, while a renewal is under way
	silent error     // what the Keychain says in place of an answer
	reads  int       // of the Keychain
	asked  func()    // once, when the Keychain is read
	ends   time.Time // when a sign-in ends
}

func newLoginWorld(t *testing.T) *loginWorld {
	return newLoginWorldIn(t, t.TempDir())
}

func newLoginWorldIn(t *testing.T, home string) *loginWorld {
	noSecurityOnPath(t)
	freshCredentialSilence(t)
	w := &loginWorld{fakeKeychain: newFakeKeychain(), t: t, live: map[string]bool{}, ends: time.Now().Add(28 * 24 * time.Hour)}
	w.store = Store{Dir: filepath.Join(home, "codex")}
	swapKeychain(t, w)
	return w
}

func (w *loginWorld) read(ctx context.Context, service, account string) ([]byte, bool, error) {
	w.reads++
	if asked := w.asked; asked != nil {
		w.asked = nil
		asked()
	}
	if w.silent != nil {
		return nil, false, w.silent
	}
	return w.fakeKeychain.read(ctx, service, account)
}

func (w *loginWorld) delete(ctx context.Context, service, account string) error {
	if w.silent != nil {
		return w.silent
	}
	return w.fakeKeychain.delete(ctx, service, account)
}

func (w *loginWorld) RoundTrip(r *http.Request) (*http.Response, error) {
	var asked struct {
		Token string `json:"refresh_token"`
	}
	_ = json.NewDecoder(r.Body).Decode(&asked)
	if during := w.during; during != nil {
		w.during = nil
		during()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.posts++
	code, body := http.StatusBadRequest, `{"error":"invalid_grant"}`
	if w.live[asked.Token] {
		delete(w.live, asked.Token)
		refresh := w.gives()
		code, body = http.StatusOK, fmt.Sprintf(`{"access_token":"access-%d","refresh_token":%q,"expires_in":28800}`, w.given, refresh)
	} else {
		w.spent++
	}
	return &http.Response{StatusCode: code, Status: http.StatusText(code), Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func (w *loginWorld) gives() string {
	w.given++
	token := fmt.Sprintf("refresh-%d", w.given)
	w.live[token] = true
	return token
}

// login is a new sign-in whose access token has left so long.
func (w *loginWorld) login(left time.Duration) CredentialInfo {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ends = w.ends.Add(time.Minute)
	refresh := w.gives()
	return CredentialInfo{AccessToken: fmt.Sprintf("access-%d", w.given), RefreshToken: refresh, ExpiresAt: time.Now().Add(left).UnixMilli(),
		RefreshTokenExpiresAt: w.ends.UnixMilli(), Scopes: []string{"user:inference"}}
}

const due = -time.Minute

func (w *loginWorld) imports(login CredentialInfo) CredentialInfo {
	w.t.Helper()
	if err := w.store.ImportProfileCredential("work", login); err != nil {
		w.t.Fatal(err)
	}
	return login
}

func (w *loginWorld) dir() string { return w.store.claudeInstancePath("work") }

// item puts a login where Claude Code puts one.
func (w *loginWorld) item(login CredentialInfo) {
	body, _ := json.Marshal(map[string]any{"claudeAiOauth": login})
	w.items[keychainItemKey{wantKeychainService(w.dir()), currentUsername(w.t)}] = body
}

func (w *loginWorld) noFile() {
	if err := os.Remove(loginPath(w.dir())); err != nil {
		w.t.Error(err)
	}
}

// turn is the access token that a turn goes out with.
func (w *loginWorld) turn() (string, error) {
	profile, err := w.store.Profile("work")
	if err != nil {
		return "", err
	}
	account, _, _, err := w.store.RefreshCredentialDetailsIfExpired(context.Background(), &http.Client{Transport: w}, profile)
	return account.Token, err
}

func (w *loginWorld) serves(want string) {
	w.t.Helper()
	if got, err := w.turn(); err != nil || got != want {
		w.t.Fatalf("a turn goes out with %q (%v), want %q", got, err, want)
	}
}

// file is the access token in the file itself, whatever lies beside it.
func (w *loginWorld) file() string {
	body, err := os.ReadFile(loginPath(w.dir()))
	if err != nil {
		return "none"
	}
	login, err := decodeCredentialPayload(body)
	if err != nil || login == nil {
		return "torn"
	}
	return login.AccessToken
}

// claudeCodeRenews is Claude Code on the folder: it takes the item before the
// file, puts the new login into the item, and deletes the file if there was no
// item.
func (w *loginWorld) claudeCodeRenews() {
	w.t.Helper()
	login, err := w.store.keychainCredential(context.Background(), w.dir())
	hadItem := login != nil
	if !hadItem {
		login, _, err = readCredentialFile(w.dir())
	}
	if err != nil {
		w.t.Fatal(err)
	}
	next, err := RefreshCredential(context.Background(), &http.Client{Transport: w}, *login)
	if err != nil {
		w.t.Fatal(err)
	}
	if w.item(next); !hadItem {
		w.noFile()
	}
}

// Until 2026-12-26 each turn on a login in a file ran `security`, and a login
// that Claude Code had renewed stayed in the Keychain: a turn is as fast and as
// sure as its file.
func TestATurnOnAMacAsksItsFileAndNotTheKeychain(t *testing.T) {
	w := newLoginWorld(t)
	w.imports(w.login(time.Hour))
	for _, when := range []string{"signed in", "renewed by Claude Code"} {
		if when != "signed in" {
			w.claudeCodeRenews()
			w.serves("access-2")
		}
		w.reads = 0
		for range 200 {
			if _, err := w.turn(); err != nil {
				t.Fatal(err)
			}
		}
		if w.reads != 0 || len(w.items) != 0 || w.spent != 0 {
			t.Errorf("%s: 200 turns read the Keychain %d times, %d items are left, %d spent tokens were presented", when, w.reads, len(w.items), w.spent)
		}
	}
}

// A renewal wrote for the name that the account had when it began (found on
// 2026-12-24): the new login was dropped, and the old one is spent.
func TestALoginThatIsRenamedDuringItsRenewalIsKept(t *testing.T) {
	w := newLoginWorld(t)
	w.imports(w.login(due))
	w.during = func() {
		if err := w.store.RenameProfile("work", "home"); err != nil {
			t.Error(err)
		}
	}
	dir := w.dir()
	_, _ = w.turn()
	if stored, err := w.store.ReadCredential(context.Background(), dir); err != nil || stored == nil || !w.live[stored.RefreshToken] {
		t.Fatalf("%q holds %+v (%v), and the provider has spent that one", "home", stored, err)
	}
}

// Step 11, situations 3 and 4: the disk fills up during a renewal, or the folder
// takes no new name. Until 2026-12-26 the login was then lost. The full disk
// needs a Mac: SMALLDISK is the mount of a small APFS image.
func TestARenewedLoginOutlivesAFolderThatTakesNothing(t *testing.T) {
	for _, how := range []string{"a folder that takes no new name", "a full disk"} {
		t.Run(how, func(t *testing.T) {
			home, disk := t.TempDir(), os.Getenv("SMALLDISK")
			var spoil, mend func(dir string)
			if how == "a full disk" {
				if home = disk; disk == "" {
					t.Skip("no SMALLDISK")
				}
				fill := filepath.Join(disk, "fill")
				spoil = func(string) { fillDisk(fill) }
				mend = func(string) { _ = os.Remove(fill); time.Sleep(200 * time.Millisecond) }
			} else {
				if os.Geteuid() == 0 {
					t.Skip("root writes everywhere")
				}
				spoil = func(dir string) { _ = os.Chmod(dir, 0o500) }
				mend = func(dir string) {
					_ = os.Chmod(dir, 0o700)
					_ = os.Remove(filepath.Join(dir, claudeCodeRefreshLockName)) // which 0500 kept from going
					_ = os.Remove(filepath.Join(dir, claudeCodeStoreLockName))
				}
			}
			w := newLoginWorldIn(t, home)
			w.imports(w.login(due))
			dir := w.dir()
			w.during = func() { spoil(dir) }
			t.Cleanup(func() { mend(dir); _ = os.RemoveAll(w.store.Dir) })
			for range 3 {
				w.serves("access-2")
			}
			// What a move would send, and what the next process sees.
			if stored, err := w.store.ReadCredential(context.Background(), dir); err != nil || !w.live[stored.RefreshToken] {
				t.Fatalf("a reader sees %+v (%v), and the provider has spent that one", stored, err)
			}
			mend(dir)
			w.serves("access-2")
			if left, _ := filepath.Glob(filepath.Join(dir, "..credentials.json.after-*")); w.file() != "access-2" || len(left) != 0 || w.spent != 0 {
				t.Fatalf("with room again the file holds %s, %d lie beside it, and %d spent tokens were presented", w.file(), len(left), w.spent)
			}
		})
	}
}

func fillDisk(path string) {
	file, err := os.Create(path)
	if err != nil {
		return
	}
	defer file.Close()
	for range 3 {
		for size := 1 << 20; size > 0; size /= 2 {
			body := make([]byte, size)
			_, _ = rand.Read(body)
			for err := error(nil); err == nil; {
				_, err = file.Write(body)
			}
		}
		_ = file.Sync()
	}
}

// A login that lies beside its file follows the pair in that file, also when
// Claude Code has moved the pair into its item meanwhile: the item is taken back
// and the newer login is not written over.
func TestALoginBesideItsFileOutlivesClaudeCode(t *testing.T) {
	w := newLoginWorld(t)
	old := w.imports(w.login(due))
	next, err := RefreshCredential(context.Background(), &http.Client{Transport: w}, old)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := credentialPayload(next)
	if err := os.WriteFile(filepath.Join(w.dir(), "..credentials.json.after-"+loginVersion(&old)[:16]), body, 0o600); err != nil {
		t.Fatal(err)
	}
	w.item(old)
	w.noFile()
	if w.serves("access-2"); w.spent != 0 || w.file() != "access-2" {
		t.Fatalf("%d spent tokens were presented, and the file holds %s", w.spent, w.file())
	}
}

// Step 11, cases 3, 5 and 6 of the attacks of 2026-12-22: a sign-in needs no
// Keychain, and the item that it could not delete does not come back over it. A
// setup token has no end date to tell the two by, so there nothing is changed.
func TestASignInWhileTheKeychainIsLocked(t *testing.T) {
	w := newLoginWorld(t)
	if _, err := w.store.CreateProfile("work"); err != nil {
		t.Fatal(err)
	}
	old := w.login(9 * time.Hour)
	w.item(old)
	w.silent = errors.New("exit status 36")
	if err := w.store.ImportProfileCredential("work", SetupTokenCredential("sk-ant-oat01-made-up", time.Now())); err == nil {
		t.Error("a setup token was stored beside an item that may win over it")
	}
	if w.file() != "none" {
		t.Errorf("a refused import left %s in the file", w.file())
	}
	w.imports(w.login(due))
	w.serves("access-3")
	w.silent = nil
	soon := w.login(due)
	soon.RefreshTokenExpiresAt = w.ends.Add(-time.Minute).UnixMilli() // the login of access-3, due again
	body, _ := credentialPayload(soon)
	if err := os.WriteFile(loginPath(w.dir()), body, 0o600); err != nil {
		t.Fatal(err)
	}
	if token, err := w.turn(); err != nil || token == old.AccessToken || len(w.items) != 0 || w.spent != 0 {
		t.Fatalf("once it opens a turn goes out with %q (%v), %d items are left", token, err, len(w.items))
	}
}

// The file is the older one where Claude Code renewed a login that was in both,
// and only the Keychain can say so. While it is locked the spent token goes out
// once, not with each turn, and nothing is held against the account; but a store
// that never answers is a verdict in the end (the owner, 2026-09-28).
func TestARefusalIsNoVerdictWhileTheKeychainIsSilent(t *testing.T) {
	for _, opens := range []bool{true, false} {
		w := newLoginWorld(t)
		now := withSilenceClock(t, time.Now())
		w.item(w.imports(w.login(due)))
		w.claudeCodeRenews()
		w.silent = errors.New("exit status 36")
		for range 5 {
			if _, err := w.turn(); !errors.Is(err, ErrCredentialUnchecked) || strings.Contains(err.Error(), "invalid_grant") {
				t.Fatalf("a turn says %v, want no verdict", err)
			}
			*now = now.Add(time.Minute)
		}
		if w.spent != 1 {
			t.Fatalf("the spent token was presented %d times", w.spent)
		}
		if opens {
			w.silent = nil
			w.serves("access-2")
			continue
		}
		var err error
		for range 4 {
			_, err = w.turn()
			*now = now.Add(5 * time.Minute)
		}
		if !errors.Is(err, ErrCredentialUnavailable) || w.spent != 1 {
			t.Fatalf("after %s of silence a turn says %v, want a verdict; the spent token was presented %d times", credentialSilenceVerdictAfter, err, w.spent)
		}
	}
}

// A Keychain that reads and does not delete, or that hangs, holds up no renewal.
func TestARenewalGoesOnWithoutTheKeychain(t *testing.T) {
	for name, trouble := range map[string]func(*loginWorld){
		"it does not delete": func(w *loginWorld) { w.item(w.imports(w.login(due))); w.deleteErr = errors.New("exit status 36") },
		"it hangs":           func(w *loginWorld) { w.imports(w.login(due)); w.silent = errSecurityReadHung },
	} {
		t.Run(name, func(t *testing.T) {
			w := newLoginWorld(t)
			trouble(w)
			w.reads = 0
			w.serves("access-2")
			if w.reads != 1 || w.file() != "access-2" {
				t.Fatalf("a renewal asked it %d times, and the file holds %s", w.reads, w.file())
			}
		})
	}
}

// Claude Code writes down the plan of a login under its store lock alone, which
// makes an item with the old pair and deletes the file, also in the middle of a
// renewal. It would read that item first, with a spent token.
func TestAnItemThatAppearsDuringARenewalDoesNotStay(t *testing.T) {
	w := newLoginWorld(t)
	old := w.imports(w.login(due))
	w.during = func() { w.item(old); w.noFile() }
	w.serves("access-2")
	if w.file() != "access-2" || len(w.items) != 0 {
		t.Fatalf("the file holds %s, and %d items are left for Claude Code to read first", w.file(), len(w.items))
	}
}

// Fields that this program does not know were dropped at each renewal: Claude
// Code's own of the login, and what it keeps beside it, such as its sign-ins to
// MCP servers (found on 2026-12-24). A new sign-in keeps the second kind, since
// the browser step has a folder of its own.
func TestWhatClaudeCodeKeepsInTheFileStays(t *testing.T) {
	w := newLoginWorld(t)
	w.imports(w.login(due))
	body, _ := os.ReadFile(loginPath(w.dir()))
	body = []byte(strings.Replace(strings.Replace(string(body), `"claudeAiOauth": {`, `"claudeAiOauth": {"clientId": "of-the-login",`, 1), "{", `{"mcpOAuth": {"a": "of-the-folder"},`, 1))
	if err := os.WriteFile(loginPath(w.dir()), body, 0o600); err != nil {
		t.Fatal(err)
	}
	holds := func(when, what string, want bool) {
		if body, _ := os.ReadFile(loginPath(w.dir())); strings.Contains(string(body), what) != want {
			t.Errorf("after %s the file holds %s: %v, want %v", when, what, !want, want)
		}
	}
	w.serves("access-2")
	holds("a renewal", "of-the-login", true)
	holds("a renewal", "of-the-folder", true)
	w.imports(w.login(time.Hour))
	holds("a sign-in", "of-the-login", false)
	holds("a sign-in", "of-the-folder", true)
}

// A torn file counted as none, and the item beside it, which may hold a spent
// token, was served (found on 2026-12-24).
func TestATornLoginFileIsAVerdictAndASignInRepairsIt(t *testing.T) {
	w := newLoginWorld(t)
	w.imports(w.login(time.Hour))
	w.item(w.login(time.Hour))
	body, _ := os.ReadFile(loginPath(w.dir()))
	if err := os.WriteFile(loginPath(w.dir()), body[:len(body)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	if token, err := w.turn(); !errors.Is(err, ErrCredentialUnavailable) || w.reads > 1 {
		t.Fatalf("a turn goes out with %q (%v)", token, err)
	}
	w.imports(w.login(time.Hour))
	w.serves("access-3")
}

// A removal that is cut short leaves a name without a login, which every build
// knows, and the same command finishes it. One that the Keychain refuses changes
// nothing.
func TestARemovalDeletesTheLoginFirstAndTheNameLast(t *testing.T) {
	w := newLoginWorld(t)
	w.imports(w.login(time.Hour))
	w.silent = errors.New("exit status 36")
	if removed, err := w.store.RemoveProfile("work"); removed || err == nil {
		t.Fatalf("removed %v (%v) with an item that may be left", removed, err)
	}
	w.serves("access-1")
	w.silent = nil

	if err := os.Mkdir(w.store.lastProfilesPath()+".away", 0o700); err != nil {
		t.Fatal(err)
	}
	dir, last := w.dir(), w.store.lastProfilesPath()
	if err := errors.Join(os.Remove(last), os.MkdirAll(filepath.Join(last, "in-the-way"), 0o700)); err != nil {
		t.Fatal(err)
	}
	if removed, err := w.store.RemoveProfile("work"); removed || err == nil {
		t.Fatalf("removed %v (%v), and the list could not be written", removed, err)
	}
	if token, err := w.turn(); err == nil || w.file() != "none" {
		t.Fatalf("a turn goes out with %q, and the file holds %s", token, w.file())
	}
	if err := os.RemoveAll(last); err != nil {
		t.Fatal(err)
	}
	if removed, err := w.store.RemoveProfile("work"); !removed || err != nil {
		t.Fatalf("the same command again: %v (%v)", removed, err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the folder is still there (%v)", err)
	}
}

// A sign-in waits for whoever has the login, a renewal or a move that uploads
// it, and is the last word. What an older build writes without that lock during
// a renewal stays too: during an update both builds run.
func TestASignInIsTheLastWord(t *testing.T) {
	for _, meanwhile := range []string{"a renewal", "a renewal, by an older build", "a move"} {
		t.Run(meanwhile, func(t *testing.T) {
			w := newLoginWorld(t)
			sent := w.imports(w.login(due))
			signed, done := w.login(5*time.Hour), make(chan error, 1)
			w.during = func() {
				if meanwhile == "a renewal, by an older build" {
					body, _ := credentialPayload(signed)
					done <- os.WriteFile(loginPath(w.dir()), body, 0o600)
					return
				}
				go func() { done <- w.store.ImportProfileCredential("work", signed) }()
				time.Sleep(200 * time.Millisecond)
			}
			if meanwhile == "a move" {
				if err := w.store.HoldProfileRefresh(context.Background(), "work", func() error {
					err := w.store.MarkProfileMoving("work", "box", "")
					w.during() // the upload
					_, removeErr := w.store.RemoveProfileIfCredentialContext(context.Background(), "work", sent)
					return errors.Join(err, removeErr)
				}); err != nil {
					t.Fatal(err)
				}
			} else if _, err := w.turn(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			w.serves(signed.AccessToken)
			if profile, _ := w.store.FindProfile("work"); profile.MovingTo != "" || w.file() != signed.AccessToken {
				t.Fatalf("the file holds %s, and the mark is %q", w.file(), profile.MovingTo)
			}
		})
	}
}

// A good login lies in the Keychain, and Claude Code holds the lock that its
// way into the file needs. The turn waits a moment and goes out with it. One
// that is due waits as long as it takes.
func TestAGoodLoginIsServedThoughItCannotGetIntoItsFile(t *testing.T) {
	w := newLoginWorld(t)
	w.imports(w.login(time.Hour))
	w.noFile()
	w.item(w.login(time.Hour))
	claudeCode := startFakeClaudeCode(t, w.dir())
	began := time.Now()
	w.serves("access-2")
	if took := time.Since(began); took > 4*time.Second || w.file() != "none" {
		t.Fatalf("the turn took %s and left %s in the file", took, w.file())
	}
	claudeCode.release()
	w.serves("access-2")
	if w.file() != "access-2" {
		t.Fatalf("the file holds %s, want the login of the Keychain", w.file())
	}

	w.imports(w.login(due))
	claudeCode = startFakeClaudeCode(t, w.dir())
	time.AfterFunc(1500*time.Millisecond, claudeCode.release)
	w.serves("access-4")
}

// The folder takes nothing at the moment when a login comes out of the
// Keychain. The item is then the only copy, and it stays until there is
// another.
func TestALoginLeavesTheKeychainOnlyForItsFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes everywhere")
	}
	w := newLoginWorld(t)
	w.imports(w.login(time.Hour))
	w.noFile()
	w.item(w.login(time.Hour))
	reads := 0
	var full func()
	full = func() {
		if reads++; reads == 2 { // the first one is before the locks, which lie in the folder too
			_ = os.Chmod(w.dir(), 0o500)
			return
		}
		w.asked = full
	}
	w.asked = full
	t.Cleanup(func() { _ = os.Chmod(w.dir(), 0o700) })
	w.serves("access-2")
	if reads != 2 || w.file() != "none" || len(w.items) != 1 {
		t.Fatalf("after %d looks the file holds %s and the Keychain %d items", reads, w.file(), len(w.items))
	}
	if err := os.Chmod(w.dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	locks, _ := filepath.Glob(filepath.Join(w.dir(), ".*.lock"))
	for _, lock := range locks { // a full disk lets go of them, and this folder did not
		_ = os.Remove(lock)
	}
	w.serves("access-2")
	if w.file() != "access-2" || len(w.items) != 0 {
		t.Fatalf("with room again the file holds %s and the Keychain %d items", w.file(), len(w.items))
	}
}

// The one who asks for a new login has seen the old one refused. When the
// provider gives none, the old one is no answer.
func TestAForcedRenewalAnswersWithANewLoginOrAnError(t *testing.T) {
	w := newLoginWorld(t)
	w.imports(w.login(time.Hour))
	profile, _ := w.store.FindProfile("work")
	client := &http.Client{Transport: w}
	account, renewed, err := w.store.ForceRefreshCredential(context.Background(), client, profile)
	if err != nil || !renewed || account.Token != "access-2" || account.RenewedFrom != "access-1" {
		t.Fatalf("renewed %v to %q from %q (%v)", renewed, account.Token, account.RenewedFrom, err)
	}
	claudeCode := startFakeClaudeCode(t, w.dir())
	time.AfterFunc(1500*time.Millisecond, claudeCode.release)
	if account, _, err := w.store.ForceRefreshCredential(context.Background(), client, profile); err != nil || account.Token != "access-3" {
		t.Fatalf("Claude Code had the lock for a while, and the answer is %q (%v)", account.Token, err)
	}
	w.live = map[string]bool{}
	if account, _, err := w.store.ForceRefreshCredential(context.Background(), client, profile); err == nil {
		t.Fatalf("the provider refused, and the answer is %q", account.Token)
	}
	other := w.login(time.Hour)
	w.during = func() { // an older build signs in, which takes no lock
		if err := writeLoginFile(w.dir(), &other); err != nil {
			t.Error(err)
		}
	}
	w.live["refresh-3"] = true
	account, _, err = w.store.ForceRefreshCredential(context.Background(), client, profile)
	if err != nil || account.Token != other.AccessToken || account.RenewedFrom != "" {
		t.Fatalf("a sign-in came meanwhile, and the answer is %q from %q (%v)", account.Token, account.RenewedFrom, err)
	}
}

// Nothing reaches out of the folder of the logins, whatever a list or a caller
// names.
func TestNoLoginIsWrittenOrDeletedOutsideItsFolder(t *testing.T) {
	w := newLoginWorld(t)
	w.imports(w.login(time.Hour))
	for _, dir := range []string{"", ".", "..", "../" + filepath.Base(w.store.InstancesDir()), "/"} {
		if err := w.store.CleanupInstance(dir); err != nil {
			t.Errorf("clean up %q: %v", dir, err)
		}
		if w.file() != "access-1" {
			t.Fatalf("cleaning up %q deleted a login", dir)
		}
	}
	if err := w.store.changeProfiles(t.Context(), "test", func(data *profilesFile) error {
		data.Profiles["lost"] = Profile{Name: "lost", Dir: "../outside"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.store.ImportProfileCredential("lost", w.login(time.Hour)); err == nil {
		t.Error("a sign-in went to a folder outside the logins")
	}
	if err := w.store.RegisterProfile("new", "../outside"); err == nil {
		t.Error("a folder outside the logins got a name")
	}
	if _, err := os.Stat(filepath.Join(w.store.InstancesDir(), "..", "outside")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("there is a folder outside the logins (%v)", err)
	}
}

// The active login is one of the list as long as there is one.
func TestTheActiveLoginIsOneOfTheList(t *testing.T) {
	w := newLoginWorld(t)
	want := func(name string) {
		t.Helper()
		if got := w.store.ActiveProfile(); got != name {
			t.Fatalf("the active login is %q, want %q", got, name)
		}
	}
	w.imports(w.login(time.Hour))
	want("work")
	if err := w.store.ImportProfileCredential("play", w.login(time.Hour)); err != nil {
		t.Fatal(err)
	}
	want("work")
	if removed, err := w.store.RemoveProfile("work"); !removed || err != nil {
		t.Fatal(removed, err)
	}
	want("play")
	if removed, err := w.store.RemoveProfile("work"); removed || err != nil {
		t.Fatalf("a name that is gone: removed %v (%v)", removed, err)
	}
	if removed, err := w.store.RemoveProfile("play"); !removed || err != nil {
		t.Fatal(removed, err)
	}
	want("")
	if err := w.store.RegisterProfile("new", "new"); err != nil {
		t.Fatal(err)
	}
	want("new")
}

// A tenant's removal that was cut short is run again with what it noted, and
// takes no other login for that one.
func TestAnExactRemovalTakesOnlyTheLoginThatWasNoted(t *testing.T) {
	w := newLoginWorld(t)
	w.imports(w.login(time.Hour))
	var noted ProfileRemovalSnapshot
	if found, err := w.store.PrepareExactProfileRemovalContext(t.Context(), "work", func(s ProfileRemovalSnapshot) error { noted = s; return nil }); !found || err != nil {
		t.Fatal(found, err)
	}
	for what, other := range map[string]ProfileRemovalSnapshot{
		"another folder": {InstanceDir: "elsewhere", CredentialVersion: noted.CredentialVersion},
		"another login":  {InstanceDir: noted.InstanceDir, CredentialVersion: "another"},
	} {
		if done, err := w.store.CompleteExactProfileRemovalContext(t.Context(), "work", other); done || !errors.Is(err, ErrProfileRemovalCredentialChanged) {
			t.Fatalf("%s was noted: done %v (%v)", what, done, err)
		}
	}
	w.serves("access-1")
	for _, when := range []string{"the first time", "again"} {
		if done, err := w.store.CompleteExactProfileRemovalContext(t.Context(), "work", noted); !done || err != nil {
			t.Fatalf("%s: done %v (%v)", when, done, err)
		}
	}
	if found, err := w.store.PrepareExactProfileRemovalContext(t.Context(), "work", nil); found || err != nil {
		t.Fatalf("a name that is gone: found %v (%v)", found, err)
	}
}

// The first change of a store writes the copy of the list before the list. Who
// reads it then without the lock sees a damaged one.
func TestTheListIsReadWhenAChangeOfItHasEnded(t *testing.T) {
	w := newLoginWorld(t)
	if err := os.MkdirAll(w.store.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := w.store.lockList(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(w.store.lastProfilesPath(), []byte(`{"profiles":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	imported := make(chan error, 1)
	go func() { imported <- w.store.ImportProfileCredential("work", w.login(time.Hour)) }()
	time.Sleep(200 * time.Millisecond)
	if err := errors.Join(os.WriteFile(w.store.ProfilesPath(), []byte(`{"profiles":{}}`), 0o600), lock.Close(), <-imported); err != nil {
		t.Fatal(err)
	}
}

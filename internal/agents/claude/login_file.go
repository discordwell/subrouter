package claude

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"time"

	accountpkg "github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/fsutil"
)

// A Claude login is one file, <folder>/.credentials.json. Every write replaces
// it whole, so reading it takes no lock. Whatever changes it, a renewal, an
// import, a move or a removal, holds the login's lock and then Claude Code's
// (holdLogin).
//
// 2026-12-25, the owner, on a browser login being a private file and no
// Keychain item: "Yes; the logins refresh every month"
//
// Claude Code run on the folder on a Mac moves the login into a Keychain item
// at its own renewal and deletes the file. The next holder of the lock takes it
// back (takeLogin). Where there was an item already it leaves the file as it is,
// so before a refresh token is presented, before a login is sent away and after
// a refusal, the item is asked. Subrouter never writes an item.

func loginPath(dir string) string { return filepath.Join(dir, ".credentials.json") }

func loginVersion(c *CredentialInfo) string {
	return accountpkg.OAuthCredentialVersion(c.AccessToken, c.RefreshToken)
}

// loginBodyVersion is loginVersion for a file's body, "" for no whole login.
func loginBodyVersion(body []byte) string {
	c, err := decodeCredentialPayload(body)
	if err != nil || c == nil || c.AccessToken == "" {
		return ""
	}
	return loginVersion(c)
}

// credentialPersistTimeout is how long the write of a renewed login is tried,
// on a clock that starts when the provider has answered.
var credentialPersistTimeout = 10 * time.Second

// importTimeout is how long an import or a removal waits for a renewal or a
// move of the same login.
const importTimeout = 3 * time.Minute

// ReadCredential is the login of one folder. It takes no lock and moves
// nothing.
func (s Store) ReadCredential(ctx context.Context, dir string) (*CredentialInfo, error) {
	credential, _, err := s.readLogin(ctx, dir)
	return credential, err
}

// readLogin says also whether the login lies in its own place.
func (s Store) readLogin(ctx context.Context, dir string) (credential *CredentialInfo, settled bool, err error) {
	credential, settled, err = readCredentialFile(dir)
	if err == nil && credential == nil {
		credential, err = s.keychainCredential(ctx, dir)
		if err == nil && credential == nil {
			// Taken back into the file between the two looks.
			credential, settled, err = readCredentialFile(dir)
		}
	}
	if err == nil && credential != nil && (credentialExpired(credential, 0) || refusedUnasked(dir, credential)) {
		return credential, settled, nil // no answer yet to whether it serves, so a silence goes on
	}
	return credential, settled, observeCredentialRead(dir, err)
}

// refusedWhileSilent holds, for a folder, the login that the provider refused
// while the Keychain did not say whether Claude Code has put a newer one there.
// It is not presented again before the Keychain has answered, and the bounds of
// a store that never answers (observeCredentialRead) run meanwhile.
var refusedWhileSilent sync.Map

func refusedUnasked(dir string, login *CredentialInfo) bool {
	refused, ok := refusedWhileSilent.Load(filepath.Clean(dir))
	return ok && login != nil && refused == loginVersion(login)
}

// takenLogin is the login of a folder as takeLogin found it.
type takenLogin struct {
	login *CredentialInfo
	// silent is why the Keychain did not say whether it has a newer login.
	silent error
	// hangs says that it hung just now: a turn waits, and is not made to wait
	// for it twice.
	hangs bool
}

// takeLogin brings the login of dir into its file, for a holder of both locks:
// an item is moved into the file and deleted, and a renewed login that lies
// beside the file is put in its place. A file that cannot be read ends it: the
// item may hold a spent token. A Keychain that does not answer holds up nothing
// while there is a file.
func (s Store) takeLogin(ctx context.Context, name, dir string) (taken takenLogin, err error) {
	if taken.login, _, err = readCredentialFile(dir); err != nil {
		return takenLogin{}, observeCredentialRead(dir, err)
	}
	if systemKeychain.available() {
		if err := s.takeItem(ctx, name, dir, &taken); err != nil {
			return takenLogin{}, observeCredentialRead(dir, err)
		}
	}
	_ = observeCredentialRead(dir, nil)
	if err := fsutil.FinishReplace(loginPath(dir), loginBodyVersion); err != nil {
		slog.Warn("a renewed Claude login is still beside its file", "profile", name, "error", err)
	}
	// Whatever the item said, a login that follows the one in the file is newer.
	if newest, _, err := readCredentialFile(dir); err == nil && newest != nil {
		taken.login = newest
	}
	return taken, nil
}

func (s Store) takeItem(ctx context.Context, name, dir string, taken *takenLogin) error {
	storeLock := lockClaudeCodeStore(ctx, dir)
	defer storeLock.release()
	item, err := s.keychainCredential(ctx, dir)
	taken.hangs = errors.Is(err, errSecurityReadHung)
	// Once more: Claude Code may have moved it, and an older build's import
	// takes no lock of ours.
	login, _, fileErr := readCredentialFile(dir)
	if fileErr != nil {
		return fileErr
	}
	taken.login = login
	switch {
	case err != nil && (login == nil || refusedUnasked(dir, login)):
		return err
	case errors.Is(err, ErrCredentialUnchecked):
		taken.silent = err
		return nil
	case item == nil && login == nil && storeLock == nil:
		return credentialUnchecked(errClaudeCodeRefreshing) // it may be between the two
	case item == nil:
		return nil
	}
	if login == nil || keychainCredentialIsFresher(login, item) {
		if err := writeLoginFile(dir, item); err != nil {
			return credentialUnchecked(fmt.Errorf("move the login out of the Keychain: %w", fsutil.WithoutPath(err)))
		}
		taken.login = item
		slog.Info("a Claude login left the Keychain", "profile", name)
	}
	if err := s.deleteItems(context.WithoutCancel(ctx), dir); err != nil {
		// It is not newer than the file, so it waits for the next holder.
		taken.hangs = true
		slog.Warn("a Claude login is in its file, and its old Keychain item could not be deleted", "profile", name, "error", err)
	}
	return nil
}

func writeLoginFile(dir string, credential *CredentialInfo) error {
	body, err := credentialPayload(*credential)
	if err != nil {
		return err
	}
	return writePrivateFileAtomic(loginPath(dir), body)
}

// deleteItems deletes the Keychain item under each spelling of the folder.
func (s Store) deleteItems(ctx context.Context, dir string) error {
	if !systemKeychain.available() {
		return nil
	}
	u, err := user.Current()
	if err != nil {
		return err
	}
	for _, spelling := range s.instancePathSpellings(dir) {
		if err := systemKeychain.delete(ctx, keychainService(spelling), u.Username); err != nil {
			return fmt.Errorf("delete Claude credential from keychain: %w", err)
		}
	}
	return nil
}

// HoldProfileRefresh runs hold while nobody else on this machine can change
// name's login: no process of this program, and no Claude Code. The lock's name
// is an older build's. Claude Code does not know the mark of a move, though:
// after a move cut short, one still running renews the marked login here while
// the server renews it there, so a move needs it stopped first.
//
// Lock order: the account-disk transaction, when the caller takes it, then
// these two, then the list's.
func (s Store) HoldProfileRefresh(ctx context.Context, name string, hold func() error) error {
	if _, err := s.Profile(name); err != nil {
		return err
	}
	dir := s.claudeInstancePath(name)
	return s.holdLogin(ctx, dir, s.stillAt(name, dir), func(*claudeCodeLock) error { return hold() })
}

// TakeLogin brings name's login into its file for a caller inside
// HoldProfileRefresh that will send it away: the Keychain may hold a newer one,
// so one that does not answer is an error.
func (s Store) TakeLogin(ctx context.Context, name string) error {
	taken, err := s.takeLogin(ctx, name, s.claudeInstancePath(name))
	return errors.Join(err, taken.silent)
}

// ProfileCredential is the login of a profile. refused is the version of one
// that the provider has just refused, or "". Claude Code may have put the next
// one into its item, so a login that is still the refused one is looked for
// there before anybody believes the refusal.
func (s Store) ProfileCredential(ctx context.Context, profile Profile, refused string) (credential *CredentialInfo, err error) {
	dir := s.claudeInstancePath(profile.Name)
	credential, err = s.ReadCredential(ctx, dir)
	if err != nil || credential == nil || loginVersion(credential) != refused || !systemKeychain.available() {
		return credential, err
	}
	err = s.holdLogin(ctx, dir, s.stillAt(profile.Name, dir), func(*claudeCodeLock) error {
		taken, err := s.takeLogin(ctx, profile.Name, dir)
		credential = taken.login
		return errors.Join(err, taken.silent)
	})
	return credential, err
}

// profileAt is name's entry while its login is in dir. An error says that it was
// removed or signed in elsewhere since.
func (s Store) profileAt(name, dir string) (Profile, error) {
	current, err := s.Profile(name)
	if errors.Is(err, ErrCredentialUnavailable) {
		return Profile{}, err
	}
	if err != nil || profileInstancePathKey(s.PreferredInstancePath(filepath.Join(s.InstancesDir(), resolvedClaudeProfileInstanceDir(name, current)))) != profileInstancePathKey(dir) {
		return Profile{}, fmt.Errorf("Claude profile %q is no longer current", name)
	}
	return current, nil
}

func (s Store) stillAt(name, dir string) func() error {
	return func() error { _, err := s.profileAt(name, dir); return err }
}

// holdLogin takes the lock of the login in dir, asks ready whether to go on,
// and takes Claude Code's.
func (s Store) holdLogin(ctx context.Context, dir string, ready func() error, hold func(*claudeCodeLock) error) (err error) {
	lock, err := fsutil.LockFile(ctx, profileRefreshLockPath(dir))
	if err != nil {
		return observeCredentialRead(dir, credentialLockFailure(err))
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	if err := ready(); err != nil {
		return err
	}
	// Claude Code's lock lies in the folder, and somebody may have deleted that.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return observeCredentialRead(dir, credentialLockFailure(err))
	}
	codeLock, err := lockClaudeCode(ctx, dir)
	if err != nil {
		return observeCredentialRead(dir, err)
	}
	defer codeLock.release()
	return hold(codeLock)
}

// RefreshCredentialDetailsIfExpired is the login that a turn goes out with,
// renewed when it is due.
func (s Store) RefreshCredentialDetailsIfExpired(ctx context.Context, client *http.Client, profile Profile) (accounts.Account, *CredentialInfo, bool, error) {
	return s.fresh(ctx, client, profile, false)
}

func (s Store) RefreshCredentialIfExpired(ctx context.Context, client *http.Client, profile Profile) (accounts.Account, bool, error) {
	account, _, renewed, err := s.fresh(ctx, client, profile, false)
	return account, renewed, err
}

// ForceRefreshCredential renews a login that is not due, unless somebody else
// has done so meanwhile.
func (s Store) ForceRefreshCredential(ctx context.Context, client *http.Client, profile Profile) (accounts.Account, bool, error) {
	account, _, renewed, err := s.fresh(ctx, client, profile, true)
	return account, renewed, err
}

// fresh is the one place that presents a Claude refresh token. The credential
// that comes back with an error is the one that was presented.
func (s Store) fresh(ctx context.Context, client *http.Client, profile Profile, force bool) (account accounts.Account, credential *CredentialInfo, renewed bool, err error) {
	name, dir := profile.Name, s.claudeInstancePath(profile.Name)
	stored, settled, err := s.readLogin(ctx, dir)
	good := err == nil && stored != nil && !credentialExpired(stored, time.Minute)
	if !force && err != nil {
		return account, nil, false, err
	}
	if !force && (stored == nil || good && settled) {
		account, err = s.servable(name, dir, stored)
		return account, stored, false, err
	}
	if !force && good {
		// It only has to go into its file, and that may cost a turn a second.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Second)
		defer cancel()
	}
	ready := func() error { _, err := s.servingProfile(name, dir); return err }
	err = s.holdLogin(ctx, dir, ready, func(codeLock *claudeCodeLock) error {
		taken, err := s.takeLogin(ctx, name, dir)
		if err != nil {
			return err
		}
		credential = taken.login
		if account, err = s.servable(name, dir, credential); err != nil {
			return err
		}
		forced := force && (!good || credential.AccessToken == stored.AccessToken)
		if credential.RefreshToken == "" || !forced && !credentialExpired(credential, time.Minute) {
			return nil
		}
		next, same, err := s.renewHeld(ctx, client, name, dir, taken, codeLock)
		if err != nil {
			return err
		}
		if same {
			account.RenewedFrom = credential.AccessToken
		}
		account.Token, account.CredentialVersion = next.AccessToken, loginVersion(next)
		credential, renewed = next, true
		return nil
	})
	if err == nil {
		return account, credential, renewed, nil
	}
	if !force && good {
		// Only the way into its file failed, and nothing was sent.
		if served, servedErr := s.servable(name, dir, stored); servedErr == nil {
			slog.Warn("a Claude login is served from where it lies and not from its file", "profile", name, "error", err)
			return served, stored, false, nil
		}
	}
	return accounts.Account{}, credential, false, err
}

// servingProfile is profileAt for a turn: a login on its way to a server is not
// this machine's to serve or renew.
func (s Store) servingProfile(name, dir string) (Profile, error) {
	current, err := s.profileAt(name, dir)
	if err == nil && current.MovingTo != "" {
		err = fmt.Errorf("%w: %q is moving to %s, which refreshes it from here on", ErrProfileMoving, name, current.MovingTo)
	}
	return current, err
}

// servable is the account that a login serves as, or why it serves none.
func (s Store) servable(name, dir string, credential *CredentialInfo) (accounts.Account, error) {
	current, err := s.servingProfile(name, dir)
	if err != nil {
		return accounts.Account{}, err
	}
	account, ok := profileAccount(current, dir, credential)
	if !ok {
		return account, noAccessTokenError(name, credential)
	}
	return account, longLivedCredentialError(name, credential, time.Now())
}

// renewHeld exchanges the refresh token of a login that takeLogin has just
// taken, and writes the login that comes back. Its caller holds both locks, so
// nobody else renews it meanwhile. same is false for another login that was
// stored during the exchange: that one is newer, and it is what comes back.
func (s Store) renewHeld(ctx context.Context, client *http.Client, name, dir string, taken takenLogin, codeLock *claudeCodeLock) (next *CredentialInfo, same bool, err error) {
	began, before := time.Now(), *taken.login
	successor, err := fsutil.HoldSuccessor(loginPath(dir), loginVersion(&before))
	if err != nil {
		return nil, false, err
	}
	defer successor.Release()
	if !codeLock.held() {
		// This process slept past the lock's end and Claude Code took it over.
		return nil, false, credentialUnchecked(fmt.Errorf("%w: its refresh lock was taken over while this one waited", errClaudeCodeRefreshing))
	}
	renewed, err := RefreshCredential(ctx, client, before)
	if err != nil && taken.silent != nil && RefreshTokenRefused(err) {
		refusedWhileSilent.Store(filepath.Clean(dir), loginVersion(&before))
		return nil, false, credentialUnchecked(fmt.Errorf("the provider refused the login in the file, and the Keychain may hold a newer one: %w", taken.silent))
	}
	if err != nil {
		logEndedLogin(name, &before, err)
		return nil, false, err
	}
	write, cancelWrite := context.WithTimeout(context.WithoutCancel(ctx), credentialPersistTimeout)
	defer cancelWrite()
	defer lockClaudeCodeStore(write, dir).release()
	// Claude Code writes what it learns about a login without taking the lock
	// of a renewal, and so does an older build's import. A login that is there
	// now and is not before is newer; one that is keeps what was written to it.
	if stored, err := s.ReadCredential(write, dir); err == nil && stored != nil && stored.AccessToken != "" {
		if loginVersion(stored) != loginVersion(&before) {
			return stored, false, nil
		}
		stored.AccessToken, stored.RefreshToken, stored.ExpiresAt = renewed.AccessToken, renewed.RefreshToken, renewed.ExpiresAt
		stored.RefreshTokenExpiresAt = cmp.Or(stored.RefreshTokenExpiresAt, renewed.RefreshTokenExpiresAt)
		renewed = *stored
	}
	body, err := credentialPayload(renewed)
	if err != nil {
		return nil, false, err
	}
	if err := fsutil.Until(write, func() error { return successor.Keep(body) }); err != nil {
		slog.Error("Claude login renewed and not saved: it ends with its access token", "profile", name, "do", "sr claude addr "+name, "error", err)
	} else if err := successor.Place(); err != nil {
		slog.Warn("Claude login renewed and not in its file yet; the next turn puts it there", "profile", name, "error", err)
	} else {
		slog.Info("Claude login renewed", "profile", name, "ms", time.Since(began).Milliseconds())
	}
	// Claude Code notes the plan of a login in an item too, and reads that one
	// before the file.
	if !taken.hangs {
		if err := s.deleteItems(write, dir); err != nil {
			slog.Warn("Claude login renewed; its old Keychain item could not be deleted, and Claude Code would read that first", "profile", name, "error", err)
		}
	}
	return &renewed, true, nil
}

// ImportProfileCredential stores a login that came from outside: a browser
// login, a setup token, a move, an upload.
func (s Store) ImportProfileCredential(name string, credential CredentialInfo) error {
	if err := errors.Join(ValidateProfileNameAllowEmail(name), credential.Validate()); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), importTimeout)
	defer cancel()
	for {
		data, err := s.list(ctx)
		if err != nil {
			return err
		}
		folder := importedFolder(data, name)
		if err = s.importInto(ctx, folder, name, credential); err == nil {
			return nil
		}
		// A move or a removal that ended meanwhile took the folder with it.
		if data, listErr := s.list(ctx); listErr != nil || importedFolder(data, name) == folder {
			return err
		}
	}
}

func (s Store) importInto(ctx context.Context, folder, name string, credential CredentialInfo) error {
	if !safeProfileDir(folder) {
		return errors.New("Claude profile directory is invalid")
	}
	dir := s.PreferredInstancePath(filepath.Join(s.InstancesDir(), folder))
	return s.holdLogin(ctx, dir, func() error { return nil }, func(*claudeCodeLock) error {
		// Of two sign-ins the one that ends later is the later one
		// (keychainCredentialIsFresher), so an old item beside the new file
		// does no harm. A login without that date needs the item gone first,
		// and the old login in its file before that: a stop leaves one of them.
		dated := credential.RefreshTokenExpiresAt != 0
		old, err := s.takeLogin(ctx, name, dir)
		if err != nil && !dated && !errors.Is(err, ErrCredentialUnavailable) {
			return err
		}
		if old.login != nil {
			// The sign-ins to MCP servers are the folder's and not the login's.
			beside := map[string]json.RawMessage{}
			maps.Copy(beside, old.login.beside)
			maps.Copy(beside, credential.beside)
			credential.beside = beside
		}
		return s.changeProfiles(ctx, "import profile", func(data *profilesFile) error {
			if importedFolder(*data, name) != folder {
				return errors.New("the list of Claude logins changed")
			}
			if err := s.ensureClaudeProfileInstanceDirAvailable(*data, name, folder); err != nil {
				return err
			}
			defer lockClaudeCodeStore(ctx, dir).release()
			if err := s.deleteItems(ctx, dir); err != nil && !dated {
				return err
			}
			if err := writeLoginFile(dir, &credential); err != nil {
				return err
			}
			fsutil.DropSuccessors(loginPath(dir))
			for _, other := range s.instancePathSpellings(dir) {
				if profileInstancePathKey(other) != profileInstancePathKey(dir) {
					_ = os.Remove(loginPath(other)) // an older login
				}
			}
			now := time.Now().UTC().Format(time.RFC3339)
			profile, exists := data.Profiles[name]
			if !exists {
				profile = Profile{Name: name, CreatedAt: now}
			}
			// The new login ends a move of the old one, and nobody knows how
			// old it is.
			profile.Dir, profile.LastUsed = folder, now
			profile.MovingTo, profile.MovingSince, profile.MovingPlace, profile.Supersedes = "", "", "", nil
			data.Profiles[name] = profile
			if data.Active == "" {
				data.Active = name
			}
			return nil
		})
	})
}

// UpsertCredentialProfile stores a tenant's uploaded login.
func (s Store) UpsertCredentialProfile(name string, credential CredentialInfo) (Profile, error) {
	name = strings.TrimSpace(name)
	importErr := s.ImportProfileCredential(name, credential)
	if importErr != nil && !profileRegistryWriteCommitted(importErr) {
		return Profile{}, importErr
	}
	profile, err := s.Profile(name)
	return profile, errors.Join(importErr, err)
}

func importedFolder(data profilesFile, name string) string {
	if profile, ok := data.Profiles[name]; ok {
		return resolvedClaudeProfileInstanceDir(name, profile)
	}
	return freeProfileDir(data, importedProfileDir(name), name)
}

// RemoveProfile removes a login: its item, its file, its name in the list, its
// folder. Each step leaves something that the next run finishes, and that an
// older build understands: a name without a login.
func (s Store) RemoveProfile(name string) (removed bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), importTimeout)
	defer cancel()
	if _, err := s.list(ctx); err != nil {
		return false, err
	}
	err = s.HoldProfileRefresh(ctx, name, func() error {
		removed, err = s.removeHeldProfile(ctx, name)
		return err
	})
	if errors.Is(err, ErrNoProfile) {
		return false, nil
	}
	return removed, err
}

// ErrProfileCredentialReplaced is RemoveProfileIfCredentialContext's refusal:
// the profile holds another token pair than the one its caller read.
var ErrProfileCredentialReplaced = errors.New("Claude profile credential was replaced after it was read")

// RemoveProfileIfCredentialContext removes a login whose copy a server has, for
// a caller inside HoldProfileRefresh, and only while it is that login. An empty
// one is the name that such a removal left when it was cut short.
func (s Store) RemoveProfileIfCredentialContext(ctx context.Context, name string, expected CredentialInfo) (removed bool, err error) {
	if _, ok := s.FindProfile(name); !ok {
		return false, nil
	}
	current, err := s.ReadCredential(ctx, s.claudeInstancePath(name))
	if err != nil {
		return false, fmt.Errorf("re-read Claude profile %q before removing it: %w", name, err)
	}
	if current == nil || current.AccessToken == "" {
		if expected.AccessToken != "" {
			return false, fmt.Errorf("Claude profile %q no longer holds a credential", name)
		}
	} else if loginVersion(current) != loginVersion(&expected) {
		return false, fmt.Errorf("%w: %q", ErrProfileCredentialReplaced, name)
	}
	return s.removeHeldProfile(ctx, name)
}

func (s Store) removeHeldProfile(ctx context.Context, name string) (removed bool, err error) {
	data, err := s.list(ctx)
	if err == nil {
		// Another name in the same folder would lose its login.
		err = s.ensureClaudeProfileInstanceDirAvailable(data, name, resolvedClaudeProfileInstanceDir(name, data.Profiles[name]))
	}
	if err != nil {
		return false, err
	}
	dir := s.claudeInstancePath(name)
	if err := s.deleteItems(ctx, dir); err != nil {
		return false, fmt.Errorf("Claude profile %q could not be removed, and nothing was changed: %w", name, err)
	}
	folders := s.instancePathSpellings(dir)
	for _, folder := range folders {
		if err := os.Remove(loginPath(folder)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, fsutil.WithoutPath(err)
		}
	}
	err = s.changeProfiles(ctx, "remove profile", func(data *profilesFile) error {
		delete(data.Profiles, name)
		if data.Active == name {
			data.Active = ""
			for remaining := range data.Profiles {
				data.Active = remaining
				break
			}
		}
		return nil
	})
	if err != nil && !profileRegistryWriteCommitted(err) {
		return false, err
	}
	for _, folder := range folders {
		if err := os.RemoveAll(folder); err != nil {
			slog.Warn("a removed Claude login's folder is still there, without the login", "profile", name, "error", fsutil.WithoutPath(err))
		}
	}
	return true, nil
}

// ProfileRemovalSnapshot is one exact login of the list. A tenant's removal
// names it in a journal first (internal/proxy/account_generation.go).
type ProfileRemovalSnapshot struct {
	InstanceDir       string
	CredentialVersion string
}

// noLogin is the version of a name without a login, which a removal that was
// cut short leaves. The journal takes a digest only.
var noLogin = fmt.Sprintf("%x", sha256.Sum256(nil))

// ErrProfileRemovalCredentialChanged is a login that is not the one that was to
// be removed.
var ErrProfileRemovalCredentialChanged = errors.New("Claude profile credential changed during removal")

func (s Store) SnapshotProfileRemovalContext(ctx context.Context, name string) (snapshot ProfileRemovalSnapshot, found bool, err error) {
	profile, err := s.Profile(name)
	if errors.Is(err, ErrNoProfile) {
		return snapshot, false, nil
	}
	if err != nil {
		return snapshot, false, err
	}
	dir := s.claudeInstancePath(name)
	snapshot = ProfileRemovalSnapshot{InstanceDir: resolvedClaudeProfileInstanceDir(name, profile), CredentialVersion: noLogin}
	login, err := s.ReadCredential(ctx, dir)
	if errors.Is(err, ErrCredentialUnavailable) {
		// One that is torn is removed all the same.
		if body, readErr := os.ReadFile(loginPath(dir)); readErr == nil {
			snapshot.CredentialVersion, err = fmt.Sprintf("%x", sha256.Sum256(body)), nil
		}
	}
	if login != nil {
		snapshot.CredentialVersion = loginVersion(login)
	}
	return snapshot, err == nil, err
}

// PrepareExactProfileRemovalContext hands prepare the login that is to be
// removed while nobody can change it.
func (s Store) PrepareExactProfileRemovalContext(ctx context.Context, name string, prepare func(ProfileRemovalSnapshot) error) (found bool, err error) {
	err = s.HoldProfileRefresh(ctx, name, func() error {
		snapshot, _, err := s.SnapshotProfileRemovalContext(ctx, name)
		if err != nil {
			return err
		}
		found = true
		return prepare(snapshot)
	})
	if errors.Is(err, ErrNoProfile) {
		return false, nil
	}
	return found, err
}

// CompleteExactProfileRemovalContext removes the login that expected names, or
// what a stop in the middle of that left. completed is true once it is gone.
func (s Store) CompleteExactProfileRemovalContext(ctx context.Context, name string, expected ProfileRemovalSnapshot) (completed bool, err error) {
	err = s.HoldProfileRefresh(ctx, name, func() error {
		now, _, err := s.SnapshotProfileRemovalContext(ctx, name)
		if err != nil {
			return err
		}
		if now.InstanceDir != expected.InstanceDir || now.CredentialVersion != expected.CredentialVersion && now.CredentialVersion != noLogin {
			return fmt.Errorf("%w: %q", ErrProfileRemovalCredentialChanged, name)
		}
		completed, err = s.removeHeldProfile(ctx, name)
		return err
	})
	if errors.Is(err, ErrNoProfile) {
		return true, nil
	}
	return completed, err
}

func (s Store) lockList(ctx context.Context) (*fsutil.Lock, error) {
	return fsutil.LockFile(ctx, s.ProfilesPath()+".lock")
}

// list is the list as it stands, or why it cannot be read. It is read under the
// lock, since the first change of a store writes the copy before the list.
func (s Store) list(ctx context.Context) (profilesFile, error) {
	lock, err := s.lockList(ctx)
	if err != nil {
		return profilesFile{}, err
	}
	defer lock.Close()
	return s.readProfilesStrict()
}

// errListUnchanged is a change's word that there is nothing to write.
var errListUnchanged = errors.New("the list of Claude logins stays as it is")

// changeProfiles is the one place that changes the list. It reads it under the
// same lock, so a change that another process has just made stays.
func (s Store) changeProfiles(ctx context.Context, operation string, change func(*profilesFile) error) error {
	lock, err := s.lockList(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	data, err := s.readProfilesStrict()
	if err != nil {
		return err
	}
	if err := change(&data); errors.Is(err, errListUnchanged) {
		return nil
	} else if err != nil {
		return err
	}
	return reportCommittedProfileRegistryWrite(operation, s.writeProfiles(data))
}

// SettleProfiles brings the list and its copy in line at the daemon's start.
func (s Store) SettleProfiles(ctx context.Context) error {
	lock, err := s.lockList(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	_, err = s.settleProfiles()
	return err
}

// CleanupInstance deletes the folder of a browser login that no name was given.
func (s Store) CleanupInstance(dir string) error {
	if !safeProfileDir(dir) {
		return nil
	}
	path := filepath.Join(s.InstancesDir(), dir)
	if err := s.deleteItems(context.Background(), path); err != nil {
		return err
	}
	for _, folder := range s.instancePathSpellings(path) {
		if err := os.RemoveAll(folder); err != nil {
			return err
		}
	}
	return nil
}

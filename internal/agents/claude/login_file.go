package claude

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	accountpkg "github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/fsutil"
)

func loginPath(dir string) string { return filepath.Join(dir, ".credentials.json") }

func loginVersion(c *CredentialInfo) string {
	return accountpkg.OAuthCredentialVersion(c.AccessToken, c.RefreshToken)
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
	for _, spelling := range s.instancePathSpellings(dir) {
		if err := deleteKeychainCredentialContext(ctx, spelling); err != nil {
			return err
		}
	}
	return nil
}

// removalTimeout is how long a removal waits for a renewal or a move of the
// same login.
const removalTimeout = 3 * time.Minute

// RemoveProfile removes a login: its item, its file, its name in the list, its
// folder. Each step leaves something that the next run finishes, and that an
// older build understands: a name without a login.
func (s Store) RemoveProfile(name string) (removed bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), removalTimeout)
	defer cancel()
	if _, err := s.list(ctx); err != nil {
		return false, err
	}
	err = s.HoldProfileRefresh(ctx, name, func() error {
		removed, err = s.removeHeldProfile(ctx, name, nil)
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
	return s.removeHeldProfile(ctx, name, func(current *CredentialInfo, err error) error {
		if err != nil {
			return fmt.Errorf("re-read Claude profile %q before removing it: %w", name, err)
		}
		if current == nil || current.AccessToken == "" {
			if expected.AccessToken != "" {
				return fmt.Errorf("Claude profile %q no longer holds a credential", name)
			}
		} else if loginVersion(current) != loginVersion(&expected) {
			return fmt.Errorf("%w: %q", ErrProfileCredentialReplaced, name)
		}
		return nil
	})
}

func (s Store) removeHeldProfile(ctx context.Context, name string, check func(*CredentialInfo, error) error) (removed bool, err error) {
	dir := s.claudeInstancePath(name)
	folders := s.instancePathSpellings(dir)
	err = s.changeProfiles(ctx, "remove profile", func(data *profilesFile) error {
		folder := resolvedClaudeProfileInstanceDir(name, data.Profiles[name])
		// Another name in the same folder would lose its login.
		if err := s.ensureClaudeProfileInstanceDirAvailable(*data, name, folder); err != nil {
			return err
		}
		// An import takes the list's lock and then these.
		locks, err := lockProfileCredentialPaths(ctx, folders)
		if err != nil {
			return err
		}
		defer closeProfileCredentialLocks(locks)
		if check != nil {
			if err := check(s.readCredential(ctx, dir)); err != nil {
				return err
			}
		}
		if err := s.deleteItems(ctx, dir); err != nil {
			return fmt.Errorf("Claude profile %q could not be removed, and nothing was changed: %w", name, err)
		}
		for _, folder := range folders {
			if err := os.Remove(loginPath(folder)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return withoutPath(err)
			}
		}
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
			slog.Warn("a removed Claude login's folder is still there, without the login", "profile", name, "error", withoutPath(err))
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
	if err == nil && login == nil || errors.Is(err, ErrCredentialUnavailable) {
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
		completed, err = s.removeHeldProfile(ctx, name, nil)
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

// changeProfiles changes the list under its lock.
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
	if err := change(&data); err != nil {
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

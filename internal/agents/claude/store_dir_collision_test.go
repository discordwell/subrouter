package claude

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A box takes two names that differ only in case for one account and writes one
// login over the other, so no account gets a new name of that kind.
func TestCaseTwinsAreRefused(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	mustCreate(t, store, "main")
	mustCreate(t, store, "other")
	if err := store.RenameProfile("other", "MAIN"); err == nil {
		t.Fatal("RenameProfile made a case twin")
	}
	// Re-casing a profile's own name is not a twin.
	mustRename(t, store, "main", "Main")
}

// A free name is not a free folder: a renamed account keeps the one of its first
// name. A new login under that name had it too, and wrote over the other's, or
// took it along when it was removed.
func TestImportNeverOverwritesAnotherProfilesCredential(t *testing.T) {
	old := CredentialInfo{AccessToken: "first", RefreshToken: "first-r"}
	for name, tc := range map[string]struct {
		owns func(store Store) error // gives "owner" the folder that the newcomer's name leads to
		name string
	}{
		"renamed": {func(store Store) error {
			return errors.Join(store.ImportProfileCredential("alice@x.com", old), store.RenameProfile("alice@x.com", "owner"))
		}, "alice@x.com"},
		"a name that is written alike": {func(store Store) error {
			return errors.Join(store.ImportProfileCredential("first.last@example.com", old), store.RenameProfile("first.last@example.com", "owner"))
		}, "first+last@example.com"},
		"renamed twice, so the second choice is taken too": {func(store Store) error {
			return errors.Join(store.ImportProfileCredential("chips", old), store.RenameProfile("chips", "cookie"),
				store.ImportProfileCredential("chips", old), store.RenameProfile("chips", "owner"))
		}, "chips"},
		"a folder that differs only in case": {func(store Store) error {
			err := store.ImportProfileCredential("owner", old)
			first, twin := store.InstancePath("owner"), strings.ToUpper(importedProfileDir("work"))
			return errors.Join(err, os.Rename(first, filepath.Join(store.InstancesDir(), twin)), store.updateProfile("owner", func(profile *Profile) bool { profile.Dir = twin; return true }))
		}, "work"},
	} {
		t.Run(name, func(t *testing.T) {
			swapKeychain(t, newFakeKeychain())
			store := Store{Dir: t.TempDir()}
			if err := tc.owns(store); err != nil {
				t.Fatal(err)
			}
			if err := store.ImportProfileCredential(tc.name, CredentialInfo{AccessToken: "newcomer", RefreshToken: "newcomer-r"}); err != nil {
				t.Fatal(err)
			}
			if a, b := store.InstancePath("owner"), store.InstancePath(tc.name); strings.EqualFold(filepath.Clean(a), filepath.Clean(b)) {
				t.Errorf("both live in %s", a)
			}
			if removed, err := store.RemoveProfile(tc.name); err != nil || !removed {
				t.Fatalf("the newcomer is removed: %v (%v)", removed, err)
			}
			if held, err := store.ReadCredential(t.Context(), store.InstancePath("owner")); err != nil || held == nil || held.AccessToken != "first" {
				t.Errorf("the owner's login is %+v (%v)", held, err)
			}
		})
	}
}

// An older list can have two names in one folder: removing one would take the
// login of the other.
func TestARemovalNeverTakesTheLoginOfAnotherName(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	dir := mustCreate(t, store, "work")
	if err := os.Symlink(dir, filepath.Join(store.InstancesDir(), "alias")); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	if err := store.changeProfiles(t.Context(), func(data *profilesFile) error {
		data.Profiles["home"] = Profile{Name: "home", Dir: "alias"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := writeLoginFile(dir, &CredentialInfo{AccessToken: "access", RefreshToken: "refresh"}); err != nil {
		t.Fatal(err)
	}
	if removed, err := store.RemoveProfile("work"); removed || err == nil {
		t.Fatalf("removed %v (%v), and %q lives there too", removed, err, "home")
	}
	if login, err := store.ReadCredential(t.Context(), dir); err != nil || login == nil {
		t.Fatalf("%q holds %+v (%v)", "home", login, err)
	}
}

func mustRename(t *testing.T, store Store, from, to string) {
	t.Helper()
	if err := store.RenameProfile(from, to); err != nil {
		t.Fatalf("rename %q -> %q: %v", from, to, err)
	}
}

func mustCreate(t *testing.T, store Store, name string) string {
	t.Helper()
	path, err := store.CreateProfile(name)
	if err != nil {
		t.Fatalf("create %q: %v", name, err)
	}
	return path
}

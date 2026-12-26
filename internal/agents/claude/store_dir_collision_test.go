package claude

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A free NAME is not a free directory. RenameProfile keeps its directory, so a
// new profile under the old name computed the renamed profile's directory; the
// two then shared one credential, and removing either -- which is what moving
// one to a server does -- deleted both (PATCHES §19).
func TestCreateProfileNeverSharesAnotherProfilesDirectory(t *testing.T) {
	for fresh, setup := range map[string]func(store Store){
		// Two renames away from one name: both the flat and the digest
		// directory are owned.
		"chips": func(store Store) {
			mustCreate(t, store, "chips")
			mustRename(t, store, "chips", "cookie")
			mustCreate(t, store, "chips")
			mustRename(t, store, "chips", "owner")
		},
		// An email's FIRST choice is already its digest directory, so the
		// fallback must go past it. This used to refuse the name forever.
		"alice@corp.com": func(store Store) {
			mustCreate(t, store, "alice@corp.com")
			mustRename(t, store, "alice@corp.com", "owner")
		},
		// The default macOS volume is case-insensitive, so `Work` on disk is
		// `work`.
		"work": func(store Store) {
			mustCreate(t, store, "owner")
			data := store.readProfiles()
			profile := data.Profiles["owner"]
			moved := os.Rename(filepath.Join(store.InstancesDir(), profile.Dir), filepath.Join(store.InstancesDir(), "Work"))
			profile.Dir = "Work"
			data.Profiles["owner"] = profile
			if err := errors.Join(moved, store.writeProfiles(data)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		swapKeychain(t, newFakeKeychain())
		store := Store{Dir: t.TempDir()}
		setup(store)
		credential := filepath.Join(store.InstancePath("owner"), ".credentials.json")
		if err := os.WriteFile(credential, []byte(`{"claudeAiOauth":{"accessToken":"owner"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if path := mustCreate(t, store, fresh); sameDir(path, store.InstancePath("owner")) || sameDir(store.InstancePath(fresh), store.InstancePath("owner")) {
			t.Errorf("%q was given the owner's directory %s", fresh, path)
		}
		if removed, err := store.RemoveProfile(fresh); err != nil || !removed {
			t.Errorf("remove %q: removed=%v err=%v", fresh, removed, err)
		}
		if _, err := os.Stat(credential); err != nil {
			t.Errorf("removing %q deleted the owner's credential: %v", fresh, err)
		}
	}
}

// A server matches Claude names case-insensitively and rotates the existing
// profile on import, so two local accounts that differ only in case would
// overwrite each other there. Refused at creation and at rename.
func TestCaseTwinsAreRefused(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	mustCreate(t, store, "main")
	if _, err := store.CreateProfile("Main"); err == nil || !strings.Contains(err.Error(), `differs from existing profile "main" only in case`) {
		t.Fatalf("CreateProfile made a case twin: %v", err)
	}
	mustCreate(t, store, "other")
	if err := store.RenameProfile("other", "MAIN"); err == nil || !strings.Contains(err.Error(), "only in case") {
		t.Fatalf("RenameProfile made a case twin: %v", err)
	}
	// Re-casing a profile's own name is not a twin.
	mustRename(t, store, "main", "Main")
}

// An import (`sr claude add` on a box, a server's account-import) had the same
// hole: nothing checked who owned the directory a new name computed.
func TestImportNeverOverwritesAnotherProfilesCredential(t *testing.T) {
	for _, tc := range []struct{ first, renamed, second string }{
		{"alice@x.com", "alice", "alice@x.com"},
		{"first.last@example.com", "first.last@example.com", "first+last@example.com"},
	} {
		swapKeychain(t, newFakeKeychain())
		store := Store{Dir: t.TempDir()}
		if err := store.ImportProfileCredential(tc.first, CredentialInfo{AccessToken: "first", RefreshToken: "first-r"}); err != nil {
			t.Fatal(err)
		}
		if tc.renamed != tc.first {
			mustRename(t, store, tc.first, tc.renamed)
		}
		if err := store.ImportProfileCredential(tc.second, CredentialInfo{AccessToken: "newcomer-access", RefreshToken: "newcomer-refresh"}); err != nil {
			t.Fatal(err)
		}
		assertSeparate(t, store, tc.renamed, tc.second)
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
	if err := store.changeProfiles(t.Context(), "test", func(data *profilesFile) error {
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

func assertSeparate(t *testing.T, store Store, first, second string) {
	t.Helper()
	a, b := store.InstancePath(first), store.InstancePath(second)
	if sameDir(a, b) {
		t.Fatalf("%q and %q share %s", first, second, a)
	}
	body, err := os.ReadFile(filepath.Join(a, ".credentials.json"))
	if err != nil {
		t.Fatalf("%q lost its credential: %v", first, err)
	}
	if strings.Contains(string(body), "newcomer") {
		t.Fatalf("%q's credential was overwritten by %q", first, second)
	}
}

func sameDir(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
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

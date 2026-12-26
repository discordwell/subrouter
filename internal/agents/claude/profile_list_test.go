package claude

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func storeWithTwoLogins(t *testing.T) Store {
	t.Helper()
	store := Store{Dir: t.TempDir()}
	for _, name := range []string{"harbor", "meadow"} {
		if err := store.ImportProfileCredential(name, CredentialInfo{
			AccessToken: "access-" + name, RefreshToken: "refresh-" + name, ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

func damageProfileList(t *testing.T, path, damage string) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err == nil {
		switch damage {
		case "torn":
			err = os.WriteFile(path, body[:len(body)/2], 0o600)
		case "empty":
			err = os.WriteFile(path, nil, 0o600)
		case "gone":
			err = os.Remove(path)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
}

// Every change is in the copy too, so a damaged list loses none: the marks of a
// move and of a newer login are written nowhere else.
func TestADamagedProfileListIsReadFromItsLastCopy(t *testing.T) {
	changes := map[string]func(Store) error{
		"a login came":          func(s Store) error { _, err := s.CreateProfile("copper"); return err },
		"another one is active": func(s Store) error { return s.SetActiveProfile("meadow") },
		"one got a new name":    func(s Store) error { return s.RenameProfile("harbor", "jetty") },
		"one is on its way":     func(s Store) error { return s.MarkProfileMoving("meadow", "box", "") },
		"one is newer there":    func(s Store) error { return s.MarkProfileSupersedes("meadow", "box") },
		"one was removed":       func(s Store) error { _, err := s.RemoveProfile("meadow"); return err },
	}
	for name, change := range changes {
		for _, damage := range []string{"torn", "empty", "gone"} {
			t.Run(name+"/"+damage, func(t *testing.T) {
				store := storeWithTwoLogins(t)
				if err := change(store); err != nil {
					t.Fatal(err)
				}
				want, err := store.readProfilesStrict()
				if err != nil {
					t.Fatal(err)
				}
				damageProfileList(t, store.ProfilesPath(), damage)

				if got := store.readProfiles(); !reflect.DeepEqual(got, want) {
					t.Errorf("a reader sees %+v, want %+v", got, want)
				}
				if err := store.ProfileListError(); err == nil || !strings.Contains(err.Error(), store.ProfilesPath()) {
					t.Errorf("the damaged file is not named: %v", err)
				}
				if err := store.SetActiveProfile("harbor"); err == nil || !strings.Contains(err.Error(), "nothing was changed") {
					t.Errorf("a command wrote over the damaged list: %v", err)
				}

				if err := store.SettleProfiles(context.Background()); err != nil {
					t.Fatal(err)
				}
				if got, err := store.readProfilesStrict(); err != nil || !reflect.DeepEqual(got, want) {
					t.Errorf("the start of the daemon left %+v, %v; want %+v", got, err, want)
				}
			})
		}
	}
}

// A change that the copy does not take is not made: the copy would say that a
// login serves here that has left for a server.
func TestAProfileListIsNeverAheadOfItsCopy(t *testing.T) {
	store := storeWithTwoLogins(t)
	damageProfileList(t, store.lastProfilesPath(), "gone")
	if err := os.Mkdir(store.lastProfilesPath(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkProfileMoving("meadow", "box", ""); err == nil {
		t.Error("the move goes on without its mark in the copy")
	}
	if meadow, _ := store.FindProfile("meadow"); meadow.MovingTo != "" {
		t.Errorf("the list has a mark that its copy lacks: %+v", meadow)
	}
}

// A list that an earlier build wrote has no copy, or an older one.
func TestTheStartOfTheDaemonCopiesTheProfileList(t *testing.T) {
	store := storeWithTwoLogins(t)
	older, err := os.ReadFile(store.lastProfilesPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkProfileMoving("meadow", "box", ""); err != nil {
		t.Fatal(err)
	}
	want := store.readProfiles()
	for _, copied := range [][]byte{nil, older} {
		if err := os.Remove(store.lastProfilesPath()); err != nil {
			t.Fatal(err)
		}
		if copied != nil {
			if err := os.WriteFile(store.lastProfilesPath(), copied, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.SettleProfiles(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got, err := readProfilesFile(store.lastProfilesPath()); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("the copy is %+v, %v; want %+v", got, err, want)
		}
	}
}

func TestAProfileListWithoutACopyIsNotAnEmptyOne(t *testing.T) {
	store := storeWithTwoLogins(t)
	damageProfileList(t, store.ProfilesPath(), "torn")
	damageProfileList(t, store.lastProfilesPath(), "gone")
	_, profileErr := store.Profile("harbor")
	_, _, matchErr := store.MatchProfile("harbor")
	_, accountsErr := store.ListAccounts(context.Background())
	for _, err := range []error{profileErr, matchErr, accountsErr, store.SettleProfiles(context.Background())} {
		if !errors.Is(err, ErrCredentialUnavailable) || !strings.Contains(err.Error(), store.ProfilesPath()) {
			t.Errorf("got %v, want the file that cannot be read", err)
		}
	}
	if fresh := (Store{Dir: t.TempDir()}); fresh.ProfileListError() != nil {
		t.Errorf("a store without a login: %v", fresh.ProfileListError())
	}
}

// Two commands change the list at once. Whichever waits goes by the list that
// the other one left, or a login that was just added is gone, and one on its
// way to a server loses its mark and is renewed in both places.
func TestNoChangeOfTheListLosesAnother(t *testing.T) {
	for operation, change := range map[string]func(Store) error{
		"switch": func(s Store) error { return s.SetActiveProfile("work") },
		"rename": func(s Store) error { return s.RenameProfile("work", "play") },
		"mark":   func(s Store) error { return s.MarkProfileSupersedes("work", "home") },
		"add":    func(s Store) error { return s.RegisterProfile("new", "new") },
		"create": func(s Store) error { _, err := s.CreateProfile("new"); return err },
		"sign in": func(s Store) error {
			return s.ImportProfileCredential("work", CredentialInfo{AccessToken: "b", RefreshToken: "b"})
		},
		"remove": func(s Store) error { _, err := s.RemoveProfile("work"); return err },
	} {
		t.Run(operation, func(t *testing.T) {
			swapKeychain(t, newFakeKeychain())
			store := Store{Dir: filepath.Join(t.TempDir(), "codex")}
			for _, name := range []string{"work", "other"} {
				if err := store.ImportProfileCredential(name, CredentialInfo{AccessToken: "a", RefreshToken: "a"}); err != nil {
					t.Fatal(err)
				}
			}
			changed := make(chan error, 1)
			err := store.changeProfiles(t.Context(), "test", func(data *profilesFile) error {
				go func() { changed <- change(store) }()
				time.Sleep(200 * time.Millisecond) // it waits for the list
				other := data.Profiles["other"]
				other.MovingTo = "home"
				data.Profiles["other"] = other
				return nil
			})
			if err := errors.Join(err, <-changed); err != nil {
				t.Fatal(err)
			}
			if other, _ := store.FindProfile("other"); other.MovingTo != "home" {
				t.Fatalf("the change of another command is lost: %+v", other)
			}
		})
	}
}

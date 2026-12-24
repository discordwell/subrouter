package claude

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A list that could not be read was taken for an empty one, so the next add
// wrote back its own profile alone: the other logins stayed on disk with
// nothing that named them.
func TestAProfileListThatCannotBeReadIsNeverWrittenOver(t *testing.T) {
	login := CredentialInfo{AccessToken: "new", RefreshToken: "new-refresh", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
	for name, write := range map[string]func(Store) error{
		"create":   func(s Store) error { _, err := s.CreateProfile("new"); return err },
		"register": func(s Store) error { return s.RegisterProfile("new", "_p1") },
		"import":   func(s Store) error { return s.ImportProfileCredential("new", login) },
		"activate": func(s Store) error { return s.SetActiveProfile("alpha") },
		"rename":   func(s Store) error { return s.RenameProfile("alpha", "new") },
		"move":     func(s Store) error { return s.MarkProfileMoving("alpha", "box", "") },
		"remove":   func(s Store) error { _, err := s.RemoveProfile("alpha"); return err },
	} {
		t.Run(name, func(t *testing.T) {
			store := Store{Dir: filepath.Join(t.TempDir(), "store")}
			for _, profile := range []string{"alpha", "beta"} {
				if err := store.ImportProfileCredential(profile, login); err != nil {
					t.Fatal(err)
				}
			}
			whole, err := os.ReadFile(store.ProfilesPath())
			if err != nil {
				t.Fatal(err)
			}
			torn := string(whole[:len(whole)/2])
			if err := os.WriteFile(store.ProfilesPath(), []byte(torn), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := write(store); err == nil {
				t.Error("no error, though the list could not be read")
			}
			if after, err := os.ReadFile(store.ProfilesPath()); err != nil || string(after) != torn {
				t.Errorf("the list was written over: %q, %v", after, err)
			}
			if err := os.WriteFile(store.ProfilesPath(), whole, 0o600); err != nil {
				t.Fatal(err)
			}
			for _, profile := range []string{"alpha", "beta"} {
				if got, err := store.ReadCredential(t.Context(), store.InstancePath(profile)); err != nil || got == nil || got.AccessToken != "new" {
					t.Errorf("%s after the list was mended: %v, %v", profile, got, err)
				}
			}
		})
	}
}

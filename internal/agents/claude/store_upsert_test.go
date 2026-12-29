package claude

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUpsertCredentialProfilePreservesExistingDirectoryWithoutOrphan(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	const name = "existing.profile@example.com"
	const existingDir = "stable-existing-directory"
	if err := store.writeProfiles(profilesFile{Profiles: map[string]Profile{
		name: {Name: name, CreatedAt: "2026-08-28T00:00:00Z", Dir: existingDir},
	}}); err != nil {
		t.Fatal(err)
	}
	profile, err := store.UpsertCredentialProfile(name, CredentialInfo{
		AccessToken: "new-access", RefreshToken: "new-refresh",
	})
	if err != nil {
		t.Fatal(err)
	}
	if profile.Dir != existingDir {
		t.Fatalf("profile directory = %q, want %q", profile.Dir, existingDir)
	}
	entries, err := os.ReadDir(store.InstancesDir())
	if err != nil {
		t.Fatal(err)
	}
	directories := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			directories = append(directories, entry.Name())
		}
	}
	if len(directories) != 1 || directories[0] != existingDir {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("profile directories = %v, want only existing directory", names)
	}
	if orphan := importedProfileDir(name); orphan == existingDir {
		t.Fatal("test existing directory unexpectedly equals derived directory")
	} else if _, err := os.Stat(filepath.Join(store.InstancesDir(), orphan)); !os.IsNotExist(err) {
		t.Fatalf("derived orphan directory exists: %v", err)
	}
}

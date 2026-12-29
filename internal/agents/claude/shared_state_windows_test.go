//go:build windows

package claude

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestSharedStateMigrationRejectsJunctionOutsideSourceRoot(t *testing.T) {
	root := t.TempDir()
	instance := filepath.Join(root, "profile")
	shared := filepath.Join(root, "shared")
	external := filepath.Join(root, "external")
	if err := os.MkdirAll(filepath.Join(instance, "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(shared, "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(external, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(external, "secret.jsonl")
	if err := os.WriteFile(secret, []byte("must stay outside migration root"), 0o600); err != nil {
		t.Fatal(err)
	}
	junction := filepath.Join(instance, "projects", "outside")
	output, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", junction, external).CombinedOutput()
	if err != nil {
		t.Fatalf("create test junction: %v: %s", err, output)
	}
	t.Cleanup(func() { _ = os.RemoveAll(junction) })

	store := Store{Dir: root, SharedStateDir: shared}
	err = store.prepareSharedState(instance)
	if err == nil {
		t.Fatal("migration accepted a junction that leaves the source root")
	}
	if _, err := os.Stat(secret); err != nil {
		t.Fatalf("the file behind the junction: %v", err)
	}
}

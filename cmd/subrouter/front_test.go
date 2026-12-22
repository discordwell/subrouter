package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The front is for tests until the step that takes out what it replaces, so no
// recipe that makes a build for a machine names its tag, and both deploy scripts
// refuse such a build.
func TestNoBuildForAMachineHasTheFront(t *testing.T) {
	if frontCarries {
		t.Skip("this is the build for tests")
	}
	const tag = "subrouter_front"
	root := filepath.Join("..", "..")
	refuse := map[string]bool{"ops/deploy/lightsail/deploy-box.sh": false, "ops/deploy/macos/deploy-laptop.sh": false}
	for _, from := range []string{"Makefile", "Dockerfile", "install.sh", "scripts", "deploy", "ops", ".github"} {
		err := filepath.WalkDir(filepath.Join(root, from), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			text, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(text), tag) {
				return err
			}
			name, _ := filepath.Rel(root, path)
			if _, mayRefuse := refuse[name]; mayRefuse && strings.Contains(string(text), "grep -aq '"+tag+" is for tests'") {
				refuse[name] = true
			} else if name != ".github/workflows/net.yml" {
				t.Errorf("%s names the tag %s", name, tag)
			}
			return nil
		})
		if err != nil {
			t.Error(err)
		}
	}
	for name, does := range refuse {
		if !does {
			t.Errorf("%s does not refuse a build with the tag %s", name, tag)
		}
	}
}

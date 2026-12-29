//go:build !windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Claude Code reads its token from a file that sr writes for the one start, and which goes when sr is killed as well: a second process
// sees to that. The test starts itself as the sr that is killed. What starts here with a token in its environment gives that process
// none: any program of the same person can read it there.
func TestClaudeSettingsGuardianRemovesFileAfterLauncherSIGKILL(t *testing.T) {
	if marker := os.Getenv("SUBROUTER_CLAUDE_GUARDIAN_MARKER"); marker != "" {
		claudeSettingsAfterWriteHook = func(settingsPath string) {
			_ = os.WriteFile(marker+".new", []byte(settingsPath), 0o600)
			_ = os.Rename(marker+".new", marker)
			time.Sleep(time.Hour) // without a clock Go ends the process itself, as a deadlock
		}
		_, _, err := attachClaudeLaunchSettings(exec.Command("true"), []byte(`{"env":{"TOKEN":"secret"}}`))
		t.Fatalf("attach unexpectedly escaped after-write hook: %v", err)
	}
	root := t.TempDir()
	marker := filepath.Join(root, "settings-path")
	eventually := func(what string, is func() bool) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); !is(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
		}
	}
	launcher := exec.Command(os.Args[0], "-test.run=^TestClaudeSettingsGuardianRemovesFileAfterLauncherSIGKILL$")
	launcher.Env = append(os.Environ(), "TMPDIR="+root, "SUBROUTER_CLAUDE_GUARDIAN_MARKER="+marker)
	if err := launcher.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = launcher.Process.Kill() }()
	var settings []byte
	eventually("fixture: no settings were written", func() (written bool) {
		settings, _ = os.ReadFile(marker)
		return len(settings) > 0
	})
	if _, err := os.Stat(string(settings)); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	_ = launcher.Process.Kill()
	_ = launcher.Wait()
	eventually("the token is still on the disk in "+string(settings), func() bool {
		_, err := os.Stat(filepath.Dir(string(settings)))
		return os.IsNotExist(err)
	})

	guardian := newClaudeSettingsGuardianCommand("/opaque/subrouter", root, nil, []string{"TMPDIR=" + root, "ANTHROPIC_AUTH_TOKEN=srt_secret", "ANTHROPIC_BASE_URL=https://router.example/t/srt_secret"})
	if given := strings.Join(append(guardian.Args, guardian.Env...), " "); strings.Contains(given, "srt_secret") {
		t.Errorf("the second process is given the token: %s", given)
	}
}

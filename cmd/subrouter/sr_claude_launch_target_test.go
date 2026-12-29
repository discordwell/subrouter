package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/agents/claude"
)

// launchTargetEnv points localBaseURL at a test daemon.
func launchTargetEnv(t *testing.T, local string) {
	t.Helper()
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", local)
}

func noopStarter() daemonStarter { return func() error { return nil } }

// deadServerURL is an address nothing listens on, standing in for an
// unreachable host. The port of a listener that was closed is not one: the
// system may give it to the next listener.
const deadServerURL = "http://127.0.0.1:1"

// Upstream narrowed claudeLaunchesAgent to bare and `proxy` (f39439a). That
// merges without a conflict and sends `sr claude --flag` and `sr claude <name>`
// straight to a local profile, past the local daemon -- no PATCHES 15 spill,
// no PATCHES 16 peer fall-through. This drives srRunner.claude itself, because
// claudeLaunchTargetTo's own tests stay green through that revert.
func TestSRClaudeFlagAndProfileLaunchesGoThroughTheLocalPool(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "flag", args: []string{"--model", "opus"}},
		{name: "profile", args: []string{"work", "-p", "hi"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("SUBROUTER_STATE_DIR", filepath.Join(home, "state"))
			t.Setenv("SUBROUTER_CLOUD_CONFIG", filepath.Join(home, "missing-cloud.json"))
			local := healthServer(t, http.StatusOK)
			launchTargetEnv(t, local.URL)
			if _, err := claude.DefaultStore().CreateProfile("work"); err != nil {
				t.Fatal(err)
			}

			binDir := filepath.Join(home, "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatal(err)
			}
			settingsCopy := filepath.Join(home, "launch-settings.json")
			script := "#!/bin/sh\nprevious=\nfor arg in \"$@\"; do\n  if [ \"$previous\" = --settings ]; then cat \"$arg\" > " +
				shellQuote(settingsCopy) + "; fi\n  previous=$arg\ndone\n"
			if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			runner := srRunner{program: "sr", in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
			if err := runner.claude(context.Background(), tc.args); err != nil {
				t.Fatalf("sr claude %v: %v", tc.args, err)
			}
			body, err := os.ReadFile(settingsCopy)
			if err != nil {
				t.Fatalf("Claude was not launched with pool settings: %v", err)
			}
			var settings struct {
				Env map[string]string `json:"env"`
			}
			if err := json.Unmarshal(body, &settings); err != nil {
				t.Fatal(err)
			}
			if !sameEndpoint(settings.Env["ANTHROPIC_BASE_URL"], local.URL) {
				t.Fatalf("sr claude %v launched against %q, want the local daemon %q",
					tc.args, settings.Env["ANTHROPIC_BASE_URL"], local.URL)
			}
			if settings.Env["ANTHROPIC_CUSTOM_HEADERS"] != "X-Subrouter-Agent: claude" {
				t.Fatalf("pool launch lost the agent marker: %+v", settings.Env)
			}
		})
	}
}

// One thing in a profile's folder that this user may not move keeps none of its
// other chats out of ~/.claude (on 2026-12-29 a chat that root had made did, for
// good and without a word). The launch says in one line what stays and why, runs,
// and tries it again the next time.
func TestALaunchSharesEveryChatThatCanMove(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("nothing is closed to root")
	}
	home := sandboxHostConfig(t)
	launchTargetEnv(t, healthServer(t, http.StatusOK).URL)
	writeRecordingClaudeCLIWithArgs(t)
	profile, shared := emptyClaudeProfile(t, claude.DefaultStore(), "work"), filepath.Join(home, ".claude")
	for _, name := range []string{"projects/-a/chat", "projects/-closed/chat", "projects/-roots/chat", "projects/-z/chat", "sessions/key", "todos/list"} {
		putFile(t, filepath.Join(profile, name), name)
	}
	// Linux gives no second name to a file of root's, so it has to be renamed.
	// Where nobody may do this without a password it is a chat like the others.
	_ = exec.Command("sudo", "-n", "chown", "0:0", filepath.Join(profile, "projects/-roots/chat")).Run()
	if err := os.Chmod(filepath.Join(profile, "projects/-closed"), 0); err != nil {
		t.Fatal(err)
	}
	launch := func() string {
		t.Helper()
		var said strings.Builder
		runner := srRunner{program: "sr", in: strings.NewReader(""), out: io.Discard, errOut: &said}
		if err := runner.claude(t.Context(), []string{"work"}); err != nil {
			t.Fatalf("%v\n%s", err, said.String())
		}
		return said.String()
	}
	there := func(name string) bool {
		_, err := os.Stat(filepath.Join(shared, name))
		return err == nil
	}

	said := launch()
	for _, name := range []string{"projects/-a/chat", "projects/-roots/chat", "projects/-z/chat", "sessions/key", "todos/list"} {
		if !there(name) {
			t.Errorf("%s is not beside the others", name)
		}
	}
	if link, err := os.Readlink(filepath.Join(profile, "projects")); err != nil || link != filepath.Join(shared, "projects") {
		t.Errorf("new chats go to %q (%v), want the shared folder", link, err)
	}
	if strings.Count(said, "-closed") != 1 || !strings.Contains(said, "permission denied") {
		t.Errorf("the launch says\n%s\nwant once that -closed was left, and why", said)
	}

	left, err := filepath.Glob(filepath.Join(profile, "projects.not-moved-*", "-closed"))
	if err != nil || len(left) != 1 {
		t.Fatalf("what was left is at %q (%v)", left, err)
	}
	if err := os.Chmod(left[0], 0o700); err != nil {
		t.Fatal(err)
	}
	if said := launch(); strings.Contains(said, "-closed") || !there("projects/-closed/chat") {
		t.Errorf("the next launch leaves it again, and says\n%s", said)
	}
	if left, _ := filepath.Glob(filepath.Join(profile, "*.not-moved-*")); len(left) != 0 {
		t.Errorf("%q is left over", left)
	}
}

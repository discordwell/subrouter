package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/config"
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

// `sr claude` starts Claude Code on this machine's pool in every form that names
// no other way, with a box in config.json as without one (found 2026-12-29: with
// one, the bare form asked "Switch to (#)" and the others started on the
// profile's own login). Upstream's claudeLaunchesAgent also sends the forms with
// a flag or a name past the daemon, and merges without a conflict (f39439a).
func TestSRClaudeStartsOnTheLocalPool(t *testing.T) {
	for _, boxed := range []bool{false, true} {
		for _, args := range [][]string{nil, {"--model", "opus"}, {"work", "-p", "hi"}} {
			t.Run(fmt.Sprintf("a box %v %q", boxed, args), func(t *testing.T) {
				sandboxHostConfig(t)
				local := healthServer(t, http.StatusOK)
				launchTargetEnv(t, local.URL)
				if boxed {
					boxesHere(t, config.Box{Name: "home", Address: "https://box.example.com", AdminToken: "made-up"})
				}
				if _, err := claude.DefaultStore().CreateProfile("work"); err != nil {
					t.Fatal(err)
				}
				recorded := writeRecordingClaudeCLI(t)
				runner := srRunner{program: "sr", in: strings.NewReader("\n"), out: io.Discard, errOut: io.Discard}
				if err := runner.claude(t.Context(), args); err != nil {
					t.Fatal(err)
				}
				doc, env := readRecordedLaunchSettings(t, filepath.Join(recorded, "settings.json"))
				// Claude Code and the provider's list decide which model runs, not sr.
				for name, value := range env {
					if value != "" && (name == "ANTHROPIC_MODEL" || strings.HasPrefix(name, "ANTHROPIC_DEFAULT_")) || doc["model"] != nil {
						t.Errorf("the launch names a model: %s=%v, %v", name, value, doc["model"])
					}
				}
				if address, _ := env["ANTHROPIC_BASE_URL"].(string); !sameEndpoint(address, local.URL) || env["ANTHROPIC_CUSTOM_HEADERS"] != "X-Subrouter-Agent: claude" {
					t.Fatalf("launched with %v, want the local daemon %s and the agent's name", env, local.URL)
				}
			})
		}
	}
}

// `sr naked claude` is Claude Code without the pool, also where the shell, the
// settings.json that sr setup wrote and the claude-route shim say the pool
// (found 2026-12-29). Values in --settings go before those in settings.json,
// and the shim leaves a launch alone whose --settings names a route.
func TestNakedClaudeRunsWithoutThePool(t *testing.T) {
	writeUserClaudeSettings(t, sandboxHostConfig(t)) // which names the pool, and a hook
	recorded := writeRecordingClaudeCLIWithArgs(t)
	pool := map[string]string{"ANTHROPIC_BASE_URL": "http://127.0.0.1:31415", "ANTHROPIC_AUTH_TOKEN": "subrouter", "ANTHROPIC_UNIX_SOCKET": "/made/up/claude.sock"}
	for name, value := range pool {
		t.Setenv(name, value)
	}
	if err := naked([]string{"claude", "hi"}); err != nil {
		t.Fatal(err)
	}
	_, env := readRecordedLaunchSettings(t, filepath.Join(recorded, "settings.json"))
	inherited, err := os.ReadFile(filepath.Join(recorded, "env"))
	if err != nil {
		t.Fatal(err)
	}
	for name := range pool {
		if value, overruled := env[name]; !overruled || value != "" || strings.Contains(string(inherited), name+"=") {
			t.Errorf("%s: %q in --settings, or in the environment", name, value)
		}
	}
	if args := readRecordedArgs(t, recorded); slices.Contains(args, "--setting-sources") || args[len(args)-1] != "hi" {
		t.Errorf("claude %q: want the person's own settings read, and their words", args)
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

// What is Claude Code's own stays as it was typed: --unix-socket in another place
// than the first, and every word after `--`. --managed-settings goes, since it
// would overrule the route.
func TestAPooledLaunchLeavesClaudesOwnWordsAlone(t *testing.T) {
	home := sandboxHostConfig(t)
	launchTargetEnv(t, healthServer(t, http.StatusOK).URL)
	recorded := writeRecordingClaudeCLIWithArgs(t)
	managed := filepath.Join(home, "managed.json")
	if err := os.WriteFile(managed, []byte(`{"env":{"ANTHROPIC_BASE_URL":"http://elsewhere.invalid"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	own := []string{"-p", "--unix-socket", "--", "--managed-settings", "words"}
	runner := srRunner{program: "sr", in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
	if err := runner.claude(t.Context(), append([]string{"--managed-settings", managed}, own...)); err != nil {
		t.Fatal(err)
	}
	if args := readRecordedArgs(t, recorded); len(args) < 2 || args[0] != "--settings" || !slices.Equal(args[2:], own) {
		t.Fatalf("claude %q, want sr's --settings and then %q", args, own)
	}
}

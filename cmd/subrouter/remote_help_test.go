package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

// realHomeAtStartup is captured before any test can t.Setenv over it, so a
// guard can tell a sandboxed HOME from the real one.
var realHomeAtStartup = os.Getenv("HOME")

// isolatedHome is the empty HOME TestMain gives the process
// (testenv.IsolateHome). Like the real one, it is a HOME no test chose.
var isolatedHome string

// ownHome gives the test a HOME and a state folder of its own, and returns the state folder.
func ownHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	state := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SUBROUTER_STATE_DIR", state)
	t.Setenv("SUBROUTER_CLOUD_CONFIG", filepath.Join(home, "cloud.json"))
	t.Setenv("SUBROUTER_CODEX_SERVER", "")
	return state
}

// A machine of its own is told of no box, and of no command that would send a credential off it (PATCHES §17): not by help, by
// Tab or by a refusal. The command that gives it a box works all the same, and from then on all of them say what it can do.
func TestAMachineIsToldOfBoxesOnceItHasOne(t *testing.T) {
	ownHome(t)
	var out bytes.Buffer
	runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: &out, errOut: &out}
	surfaces := func() map[string]string {
		refusal, old := runner.run(t.Context(), []string{"claude", "remove"}), runner.run(t.Context(), []string{"peers"})
		elsewhere := runner.run(t.Context(), []string{"remove", "work", "--server", "one"})
		return map[string]string{
			"sr help": runner.helpText(), "usage": visibleUsageText("subrouter"), "sr claude help": claudeHelpText(),
			"Tab":     strings.Join(completionCandidates(nil, ""), "\n") + strings.Join(completionCandidates([]string{"claude", "remove"}, "-"), "\n"),
			"refusal": refusal.Error(), "a removal elsewhere": strings.ReplaceAll(elsewhere.Error(), "unknown flag: --server", ""), "an old word": old.Error(), "usage of a reset": providerResetUsage(accounts.ProviderClaude),
		}
	}
	for name, text := range surfaces() {
		for _, line := range strings.Split(text, "\n") {
			if fields := strings.Fields(line); len(fields) > 1 && (fields[0] == "sr" || fields[0] == "subrouter") && isRemoteCommand(fields[1]) || isRemoteCommand(strings.TrimSpace(line)) {
				t.Errorf("%s offers %q", name, line)
			}
		}
		for _, word := range []string{"sr box", "server", "remote", "tenant", "cmux", "credential storage:", "team vault management:"} {
			if strings.Contains(strings.ToLower(text), word) {
				t.Errorf("%s names %q", name, word)
			}
		}
	}
	// The filter has not simply emptied them.
	for _, word := range []string{"setup", "doctor", "cleanup", "status", "pick"} {
		if !strings.Contains(runner.helpText(), word) || !strings.Contains(visibleUsageText("subrouter"), word) {
			t.Errorf("a help lost %q", word)
		}
	}

	runner.in = strings.NewReader(boxTestToken + "\n")
	if err := runner.run(t.Context(), []string{"box", "add", "one", "--address", "https://box.example.com", "--token-file", "-"}); err != nil {
		t.Fatal(err)
	}
	shown := surfaces()
	for name, word := range map[string]string{
		"sr help": "sr box", "usage": "subrouter box", "sr claude help": "sr claude move", "Tab": "--server", "refusal": "--server", "a removal elsewhere": "sr claude remove work --server one", "usage of a reset": "--server", "an old word": "sr box",
	} {
		if !strings.Contains(shown[name], word) {
			t.Errorf("with a box, %s does not name %s", name, word)
		}
	}
}

// The commands work where there is no box: a hosted login counts, and until somebody chooses, credentials stay on this machine.
// No daemon is asked for boxes, so a command does not need one.
func TestAHostedLoginCountsWithoutABox(t *testing.T) {
	ownHome(t)
	asked := fetchSettings
	t.Cleanup(func() { fetchSettings = asked })
	fetchSettings = func(srRunner, context.Context, bool) (report proxy.SettingsReport, available bool, err error) {
		return report, false, errors.New("no daemon")
	}
	if boxes, err := (srRunner{}).boxes(t.Context()); len(boxes) > 0 || err != nil {
		t.Errorf("a machine without a box has %d, %v", len(boxes), err)
	}
	if stored, err := cloudModeConfig(); err != nil || stored.EffectiveCredentialSource() != broker.CredentialSourceLocal {
		t.Errorf("before anybody chose: %q, %v", stored.EffectiveCredentialSource(), err)
	}
	if err := broker.SaveConfig(os.Getenv("SUBROUTER_CLOUD_CONFIG"), broker.Config{CredentialSource: broker.CredentialSourceHosted, HostedURL: "https://cmux.example",
		TenantKey: "srt_0123456789abcdef0123456789abcdef"}); err != nil {
		t.Fatal(err)
	}
	if server, remote, err := (srRunner{}).selectedRemoteServer(); err != nil || !remote || server.Name != hostedServerName {
		t.Errorf("with a hosted login a command goes to %q, %t, %v", server.Name, remote, err)
	}
}

// The environment names a box that is none, as on a machine whose last box was removed. No agent starts anywhere else instead, and
// the refusal says what to unset.
func TestALaunchForABoxThatIsNoneNamesTheVariable(t *testing.T) {
	ownHome(t)
	for _, variable := range []string{"SUBROUTER_SERVER", "SUBROUTER_CODEX_SERVER"} {
		t.Run(variable, func(t *testing.T) {
			t.Setenv(variable, "one")
			var out bytes.Buffer
			runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: &out, errOut: &out}
			if err := runner.run(t.Context(), []string{"claude", "-p", "hi"}); err == nil || !strings.Contains(err.Error(), `"one"`) || !strings.Contains(err.Error(), variable) {
				t.Errorf("%v, want a refusal that names %s", err, variable)
			}
		})
	}
}

// What cannot be read can hold a box, so the daemon is asked.
func TestAFileThatCannotBeReadCanHoldABox(t *testing.T) {
	state := ownHome(t)
	putFile(t, config.PathIn(state), "{")
	if !knowsABox() {
		t.Error("a broken file was taken for one without a box")
	}
}

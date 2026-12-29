package main

// PATCHES 162.1: a command for a box that could not be found printed two
// warnings and then did its work on this machine. `sr codex remove` for the box
// removed the account here, and `sr codex add` put the box's new login here.

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/broker"
)

// files is what this machine has on disk, by path, without what the stubs
// write down.
func (m *grammarMachine) files() map[string]string {
	m.t.Helper()
	found := map[string]string{}
	err := filepath.WalkDir(m.home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() || strings.HasSuffix(path, ".lock") {
			return err
		}
		body, err := os.ReadFile(path)
		found[path] = string(body)
		return err
	})
	if err != nil {
		m.t.Fatal(err)
	}
	return found
}

// losesItsBox is a machine that knows the box home, which gets no connection, and an account of its own.
func losesItsBox(t *testing.T) *grammarMachine {
	t.Helper()
	m := noDefaultMachine(t, "home")
	m.plantCodexAccount("alice@example.com")
	m.addSetupTokenProfile("work")
	boxesOutOfReach.Store(1000)
	return m
}

// requireRefusedWithNothingDone runs a command that names a box in its words or in the environment. The refusal has one of words,
// and nothing is done here in the box's place.
func (m *grammarMachine) requireRefusedWithNothingDone(words []string, args ...string) {
	m.t.Helper()
	before := m.files()
	out, err := m.run("sr", args...)
	if err == nil || !slices.ContainsFunc(words, func(word string) bool { return strings.Contains(err.Error(), word) }) {
		m.t.Errorf("sr %s does not say that the box could not be asked: %v\n%s", strings.Join(args, " "), err, out)
	}
	if after := m.files(); !maps.Equal(before, after) {
		m.t.Errorf("sr %s changed a file here", strings.Join(args, " "))
	}
	m.requireBoxUntouched("home", out)
}

// Every command that the environment sends to a box. A name that is no box is refused, and so is a box that does not answer.
func TestNoCommandForABoxThatCannotBeAskedIsDoneHere(t *testing.T) {
	commands := []string{
		"add codex", "codex add fresh@example.com", "add claude st --token " + testSetupToken, "add kimi", "add grok",
		"add-key --provider openrouter --key sk-or-v1-0123456789", "remove alice@example.com", "rm alice@example.com", "codex remove alice@example.com",
		"list", "usage", "pick", "codex pick", "reset", "reset --all --yes", "reset alice@example.com", "import",
		"switch alice@example.com", "switch", "g alice@example.com", "trace alice@example.com", "alice@example.com",
		"add-admin-key", "list-admin-keys", "remove-admin-key main", "attach-project main",
		"kimi list", "kimi remove work", "qwen login alice@example.com", "qwen label alice@example.com mine",
		"claude move work", "claude push work", "claude pick", "key-credit", "spend", "tenant create acme",
	}
	for _, setting := range []string{"SUBROUTER_CODEX_SERVER", "SUBROUTER_SERVER"} {
		m := losesItsBox(t)
		// The storage that somebody chose for this machine does not outweigh the machine named for one command.
		if err := broker.SaveConfig(os.Getenv("SUBROUTER_CLOUD_CONFIG"), broker.Config{Version: 1, BaseURL: "https://cmux.com", CredentialSource: broker.CredentialSourceLocal}); err != nil {
			t.Fatal(err)
		}
		t.Setenv(setting, "gone")
		for _, command := range commands {
			m.requireRefusedWithNothingDone([]string{`there is no box "gone"`}, strings.Fields(command)...)
		}
	}
	m := losesItsBox(t)
	t.Setenv("SUBROUTER_CODEX_SERVER", "")
	for _, command := range []string{"claude remove work --server home", "claude reset work --server home", "tenant create acme --server home", "claude move work home", "claude push work"} {
		m.requireRefusedWithNothingDone([]string{"the box does not answer", "only on the machine itself"}, strings.Fields(command)...)
	}
	t.Setenv("SUBROUTER_CODEX_SERVER", "home")
	for _, command := range commands {
		if command == commands[2] { // a setup token is kept here first, and is copied to the box when that answers
			continue
		}
		m.requireRefusedWithNothingDone([]string{"the box does not answer", "only on the machine itself", "will not edit local Codex state", "usage: ", "not defined: "}, strings.Fields(command)...)
	}
	if !m.holdsCodexAccount("alice@example.com") {
		t.Fatal("the account here is gone")
	}
}

// A server that is found and does not answer picks no profile of this machine.
func TestAPickForAServerThatDoesNotAnswerIsRefused(t *testing.T) {
	m := noDefaultMachine(t, "home")
	m.addSetupTokenProfile("one")
	m.addSetupTokenProfile("two")
	t.Setenv("SUBROUTER_SERVER", "home")
	m.boxes["home"].Close()
	before := agentclaude.DefaultStore().ActiveProfile()
	if out, err := m.run("sr", "claude", "pick"); err == nil || !strings.Contains(err.Error(), "home could not be read") {
		t.Fatalf("pick: %v\n%s", err, out)
	}
	if after := agentclaude.DefaultStore().ActiveProfile(); after != before {
		t.Fatalf("the active profile is %q, was %q", after, before)
	}
}

// The word local stays this machine.
func TestLocalIsStillThisMachine(t *testing.T) {
	m := losesItsBox(t)
	t.Setenv("SUBROUTER_CODEX_SERVER", "local")
	if out, err := m.run("sr", "codex", "remove", "alice@example.com"); err != nil || m.holdsCodexAccount("alice@example.com") {
		t.Fatalf("remove here: %v\n%s", err, out)
	}
}

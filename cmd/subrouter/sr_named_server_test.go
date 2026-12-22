package main

// PATCHES 162.1: a command for a server that could not be found printed two
// warnings and then did its work on this machine. `sr codex remove` for the box
// removed the account here, and `sr codex add` put the box's new login here.

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// files is what this machine has on disk, by path, without what the stubs
// write down.
func (m *grammarMachine) files() map[string]string {
	m.t.Helper()
	found := map[string]string{}
	err := filepath.WalkDir(m.home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() || strings.HasSuffix(path, ".lock") || filepath.Base(path) == "tailscale-fails" {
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

// losesItsBox is a machine whose server home cannot be found, because
// Tailscale fails. The command under test names it by setting, or, with
// setting "", it is the default server.
func losesItsBox(t *testing.T, setting string) *grammarMachine {
	t.Helper()
	m := noDefaultMachine(t, "home")
	m.plantCodexAccount("alice@example.com")
	m.addSetupTokenProfile("work")
	m.failingTailscale("home")(1000)
	if setting != "" {
		t.Setenv(setting, "home")
		return m
	}
	path := defaultSRServerStore(accounts.DefaultCodexStore()).Path
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(body), `{"servers"`, `{"default":"home","servers"`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	return m
}

// requireRefusedWithNothingDone runs a command for the lost server.
func (m *grammarMachine) requireRefusedWithNothingDone(args ...string) {
	m.t.Helper()
	before := m.files()
	out, err := m.run("sr", args...)
	if err == nil || !strings.Contains(err.Error(), `"home"`) || !strings.Contains(err.Error(), "tailscale") {
		m.t.Errorf("sr %s does not say that home could not be found: %v\n%s", strings.Join(args, " "), err, out)
	}
	after := m.files()
	for path, body := range after {
		if was, ok := before[path]; !ok || was != body {
			m.t.Errorf("sr %s wrote %s", strings.Join(args, " "), strings.TrimPrefix(path, m.home))
		}
	}
	for path := range before {
		if _, ok := after[path]; !ok {
			m.t.Errorf("sr %s removed %s", strings.Join(args, " "), strings.TrimPrefix(path, m.home))
		}
	}
	m.requireBoxUntouched("home", out)
}

func TestRemoveForAServerThatCannotBeFoundRemovesNothingHere(t *testing.T) {
	m := losesItsBox(t, "SUBROUTER_CODEX_SERVER")
	m.requireRefusedWithNothingDone("codex", "remove", "alice@example.com")
	if !m.holdsCodexAccount("alice@example.com") {
		t.Fatal("the account here is gone")
	}
}

func TestAddForAServerThatCannotBeFoundSignsNobodyInHere(t *testing.T) {
	losesItsBox(t, "SUBROUTER_CODEX_SERVER").requireRefusedWithNothingDone("codex", "add", "fresh@example.com")
}

// Every command that a selected server takes.
func TestNoCommandForAServerThatCannotBeFoundIsDoneHere(t *testing.T) {
	for _, setting := range []string{"SUBROUTER_CODEX_SERVER", "SUBROUTER_SERVER", ""} {
		m := losesItsBox(t, setting)
		for _, command := range []string{
			"add codex", "codex add fresh@example.com", "add claude st --token " + testSetupToken, "add kimi", "add grok",
			"add-key --provider openrouter --key sk-or-v1-0123456789", "remove alice@example.com", "rm alice@example.com", "codex remove alice@example.com",
			"list", "usage", "pick", "codex pick", "reset", "reset --all --yes", "reset alice@example.com", "import",
			"switch alice@example.com", "switch", "g alice@example.com", "trace alice@example.com", "alice@example.com",
			"add-admin-key", "list-admin-keys", "remove-admin-key main", "attach-project main",
			"kimi list", "kimi remove work", "qwen login alice@example.com", "qwen label alice@example.com mine",
			"claude move work", "claude push work", "claude pick", "claude remove work --server home", "claude reset work --server home",
			"key-credit", "spend", "tenant create acme", "tenant create acme --server home", "server login home", "server sync home",
		} {
			m.requireRefusedWithNothingDone(strings.Fields(command)...)
		}
	}
}

// A default that is not among the servers is a server that cannot be found.
func TestATenantForAServerThatIsNotThereIsNotMadeHere(t *testing.T) {
	m := noDefaultMachine(t, "home")
	writeServersJSON(t, `{"default":"gone","servers":[]}`)
	before := len(m.files())
	if out, err := m.run("sr", "tenant", "create", "acme"); err == nil || !strings.Contains(err.Error(), `"gone" not found`) {
		t.Fatalf("tenant create: %v\n%s", err, out)
	}
	if after := len(m.files()); after != before {
		t.Fatalf("%d files, were %d", after, before)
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

// The word local stays this machine, whatever the default is.
func TestLocalIsStillThisMachine(t *testing.T) {
	m := losesItsBox(t, "")
	t.Setenv("SUBROUTER_CODEX_SERVER", "local")
	if out, err := m.run("sr", "codex", "remove", "alice@example.com"); err != nil || m.holdsCodexAccount("alice@example.com") {
		t.Fatalf("remove here: %v\n%s", err, out)
	}
}

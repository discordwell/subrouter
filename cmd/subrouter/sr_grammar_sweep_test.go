package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/proxy"
)

// An account word under `sr codex` is the account command whatever its case, and one email alone is that account's own page
// (PATCHES §136). They went to the real Codex as its prompt, which is a paid turn.
func TestGrammarCodexAccountWordsIgnoreCase(t *testing.T) {
	for typed, canonical := range map[string]string{
		"codex Reset nobody@example.com": "codex reset nobody@example.com", "codex ISOLATION-CHECK --json": "codex isolation-check --json",
		"codex Attest-Legacy --dry-run": "codex attest-legacy --dry-run", "Codex LIST": "list", "codex alice@example.com": "alice@example.com",
	} {
		t.Run(typed, func(t *testing.T) {
			m := newGrammarMachine(t)
			m.plantCodexAccount("alice@example.com")
			serveLocalDaemonUsage(t, []proxy.AccountUsageStatus{codexRow("alice@example.com", true, 0, 20)}, true, nil)
			want, wantErr := m.run("sr", strings.Fields(canonical)...)
			got, err := m.run("sr", strings.Fields(typed)...)
			if got != want || fmt.Sprint(err) != fmt.Sprint(wantErr) {
				t.Errorf("answered\n%s%v\nwant what sr %s answers:\n%s%v", got, err, canonical, want, wantErr)
			}
			if runs := m.codexInvocations(); len(runs) > 0 {
				t.Fatalf("an account word started the real Codex: %v", runs)
			}
		})
	}
}

// The launcher's guard reads the first word under `sr codex` that the launcher itself would read as the prompt, after the options
// that it skips, so `sr codex -m o3 move` is refused as `sr codex move` is, and `sr codex -m o3 Reset <email>` starts no Codex (PATCHES
// §136). The refusal says how the word is sent all the same.
func TestGrammarCodexLauncherGuardSkipsTheLaunchersOptions(t *testing.T) {
	m := newGrammarMachine(t)
	for typed, prompt := range map[string]string{
		"codex -m o3 move": "sr codex -m o3 -- move", "codex --model=o3 Rename a b": "sr codex --model=o3 -- Rename",
		"codex -c x=1 --search push": "sr codex -c x=1 --search -- push", "codex -m o3 list": "sr codex -m o3 -- list",
		"codex --model=o3 Reset x@example.com": "sr codex --model=o3 -- Reset", "codex -m o3 isolation-check": "sr codex -m o3 -- isolation-check",
	} {
		if _, err := m.run("sr", strings.Fields(typed)...); err == nil || !strings.HasSuffix(err.Error(), "as a prompt: "+prompt) {
			t.Errorf("sr %s: %v", typed, err)
		}
	}
	if runs := m.codexInvocations(); len(runs) > 0 {
		t.Fatalf("the real Codex ran: %v", runs)
	}

	// The command it names sends the word as the prompt (the launcher puts
	// its own options before the `--`), and a prompt that is not such a word
	// still launches.
	for _, tc := range []struct {
		args               []string
		starts, promptEnds string
	}{
		{[]string{"codex", "-m", "o3", "--", "move"}, "-m o3 ", " -- move"},
		{[]string{"codex", "-m", "o3", "fix", "the", "tests"}, "-m o3 fix the tests -c ", ""},
	} {
		before := len(m.codexInvocations())
		if out, err := m.run("sr", tc.args...); err != nil {
			t.Fatalf("sr %s: %v\n%s", strings.Join(tc.args, " "), err, out)
		}
		runs := m.codexInvocations()
		if len(runs) != before+1 {
			t.Fatalf("sr %s ran Codex %d times", strings.Join(tc.args, " "), len(runs)-before)
		}
		launched := strings.SplitN(runs[before], "|", 2)[0]
		if !strings.HasPrefix(launched, tc.starts) || !strings.HasSuffix(launched, tc.promptEnds) {
			t.Fatalf("sr %s ran Codex as %q; want it to start %q and end %q", strings.Join(tc.args, " "), launched, tc.starts, tc.promptEnds)
		}
	}
}

// A command that names both providers is refused, whichever stands first, and nothing runs (PATCHES §136). The later word won once:
// `sr codex remove claude work` removed the Claude profile.
func TestGrammarACommandNamingBothProvidersIsRefused(t *testing.T) {
	for _, typed := range []string{"codex remove claude work", "claude remove codex work", "remove codex claude work", "rm Anthropic OpenAI work",
		"codex switch claude work", "codex list claude", "claude add codex a@example.com", "addr codex claude work", "codex reset claude x", "codex trace claude x"} {
		t.Run(typed, func(t *testing.T) {
			m := newGrammarMachine(t)
			m.addOAuthProfile("work")
			m.plantCodexAccount("work@example.com")
			before := m.claudeInvocations()
			if _, err := m.run("sr", strings.Fields(typed)...); err == nil || !strings.Contains(err.Error(), "names two providers") {
				t.Errorf("%v", err)
			}
			m.requireLocalProfile("work")
			if !m.holdsCodexAccount("work@example.com") || len(m.codexInvocations()) > 0 || m.claudeInvocations() != before {
				t.Error("something ran")
			}
			m.requireDaemonUntouched()
		})
	}
}

// A provider word alone in a Claude account slot is the profile's name, and a
// Claude verb that takes no account, such as help, reads no slot (PATCHES
// §136). The store refuses those words as new profile names but keeps the
// profiles that had them already, and the two-provider refusal read every
// such word as Codex: no spelling could switch, rename or remove such a
// profile, and `sr claude help codex` was refused.
func TestGrammarAProviderWordAloneInTheAccountSlotIsTheAccountsName(t *testing.T) {
	m := newGrammarMachine(t)
	for _, name := range []string{"codex", "openai", "chatgpt"} {
		m.plantProfileNamedBeforeItWasReserved(name)
	}
	for _, args := range [][]string{
		{"claude", "switch", "chatgpt"},
		{"claude", "use", "openai"},
		{"claude", "rename", "openai", "renamed"},
		{"claude", "remove", "codex"},
		{"remove", "claude", "chatgpt"},
	} {
		if out, err := m.run("sr", args...); err != nil {
			t.Fatalf("sr %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	m.requireNoLocalProfile("codex")
	m.requireNoLocalProfile("chatgpt")
	m.requireLocalProfile("renamed")
	for _, args := range [][]string{{"claude", "help", "codex"}, {"claude", "--help", "openai"}} {
		if out, err := m.run("sr", args...); err != nil || !strings.Contains(out, "sr claude") {
			t.Errorf("sr %s did not print the Claude help: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	// In a Codex slot the word is the account too, and a Codex add takes only
	// an email.
	if _, err := m.run("sr", "codex", "add", "claude"); err == nil || !strings.Contains(err.Error(), `"claude" is not an email`) {
		t.Errorf("sr codex add claude: %v", err)
	}
	if runs := m.codexInvocations(); len(runs) > 0 {
		t.Fatalf("the real Codex CLI ran: %v", runs)
	}

	// An option after the word leaves it the name: this removes the server's
	// Claude account "codex".
	boxed := newGrammarMachine(t, "home")
	boxed.boxes["home"].plant("codex")
	if out, err := boxed.run("sr", "claude", "remove", "codex", "--server", "home"); err != nil {
		t.Fatalf("with a box, sr claude remove codex --server home: %v\n%s", err, out)
	}
	if _, ok := boxed.boxes["home"].holds("codex"); ok {
		t.Fatal("the server still holds its Claude account \"codex\"")
	}
}

// plantProfileNamedBeforeItWasReserved gives this machine a Claude profile
// called name, a word the store now refuses for a new profile, as one created
// before that: an OAuth profile enrolled through the CLI, then renamed in the
// registry, keeping its directory.
func (m *grammarMachine) plantProfileNamedBeforeItWasReserved(name string) {
	m.t.Helper()
	const standIn = "standin"
	m.addOAuthProfile(standIn)
	path := agentclaude.DefaultStore().ProfilesPath()
	body, err := os.ReadFile(path)
	if err != nil {
		m.t.Fatal(err)
	}
	var registry map[string]any
	if err := json.Unmarshal(body, &registry); err != nil {
		m.t.Fatal(err)
	}
	profiles := registry["profiles"].(map[string]any)
	profile := profiles[standIn].(map[string]any)
	profile["name"] = name
	profiles[name] = profile
	delete(profiles, standIn)
	if registry["active"] == standIn {
		registry["active"] = name
	}
	if body, err = json.Marshal(registry); err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		m.t.Fatal(err)
	}
	m.requireLocalProfile(name)
}

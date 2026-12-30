package main

import (
	"fmt"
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

	// The command that it names sends the word, behind the launcher's own options, and a prompt that is no such word starts Codex.
	for _, test := range []struct{ typed, starts, ends string }{
		{"codex -m o3 -- move", "-m o3 ", " -- move"}, {"codex -m o3 fix the tests", "-m o3 fix the tests -c ", ""},
	} {
		before := len(m.codexInvocations())
		if out, err := m.run("sr", strings.Fields(test.typed)...); err != nil {
			t.Fatalf("sr %s: %v\n%s", test.typed, err, out)
		}
		runs := m.codexInvocations()
		if launched, _, _ := strings.Cut(runs[len(runs)-1], "|"); len(runs) != before+1 || !strings.HasPrefix(launched, test.starts) || !strings.HasSuffix(launched, test.ends) {
			t.Errorf("sr %s ran Codex as %q", test.typed, runs[before:])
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

// A word such as codex, alone where an account stands, is the account's name: the store refuses it for a new profile, and keeps those
// that had it before. Read as a provider it left them where nobody could switch to them, rename or remove them (PATCHES §136). help
// takes no account, so nothing is one there, and a Codex add takes an address alone.
func TestGrammarAProviderWordAloneInTheAccountSlotIsTheAccountsName(t *testing.T) {
	m := newGrammarMachine(t)
	for _, name := range []string{"codex", "openai", "chatgpt"} {
		m.addOAuthProfile("standin")
		path := agentclaude.DefaultStore().ProfilesPath()
		putFile(t, path, strings.ReplaceAll(readFile(t, path), `"standin"`, `"`+name+`"`))
		m.requireLocalProfile(name)
	}
	for _, line := range []string{"claude switch chatgpt", "claude use openai", "claude rename openai renamed", "claude remove codex", "remove claude chatgpt", "claude help codex", "claude --help openai"} {
		if out, err := m.run("sr", strings.Fields(line)...); err != nil || strings.Contains(line, "help") && !strings.Contains(out, "sr claude") {
			t.Fatalf("sr %s: %v\n%s", line, err, out)
		}
	}
	m.requireNoLocalProfile("codex")
	m.requireNoLocalProfile("chatgpt")
	m.requireLocalProfile("renamed")
	if _, err := m.run("sr", "codex", "add", "claude"); err == nil || !strings.Contains(err.Error(), `"claude" is not an email`) || len(m.codexInvocations()) > 0 {
		t.Errorf("sr codex add claude: %v, after %v", err, m.codexInvocations())
	}
	// With an option behind it too: this is the account of a box.
	boxed := newGrammarMachine(t, "home")
	boxed.boxes["home"].plant("codex")
	out, err := boxed.run("sr", "claude", "remove", "codex", "--server", "home")
	if _, still := boxed.boxes["home"].holds("codex"); err != nil || still {
		t.Errorf("sr claude remove codex --server home: %v, and the box has it: %t\n%s", err, still, out)
	}
	// The box may stand before the command as well, as for sr remove. Until 2026-12-30 this took the login of that name on this machine.
	for _, line := range []string{"claude remove work", "claude rm work", "remove claude work"} {
		both := newGrammarMachine(t, "home")
		both.addOAuthProfile("work") // first, or the new login would move to the box that has one of that name
		both.boxes["home"].plant("work")
		t.Setenv("SUBROUTER_SERVER", "home")
		out, err := both.run("sr", strings.Fields(line)...)
		t.Setenv("SUBROUTER_SERVER", "")
		if _, still := both.boxes["home"].holds("work"); err != nil || still {
			t.Errorf("SUBROUTER_SERVER=home sr %s: %v, and the box has it: %t\n%s", line, err, still, out)
		}
		both.requireLocalProfile("work")
	}
}

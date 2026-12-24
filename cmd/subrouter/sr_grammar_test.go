package main

import (
	"strings"
	"testing"
)

// foldAccountGrammar is the one place a provider word moves (PATCHES §136).
// Each spelling folds to the form the dispatch reads, a second fold changes
// nothing, and the caller's arguments are never written.
func TestFoldAccountGrammar(t *testing.T) {
	for input, want := range map[string]string{
		// add: upstream's provider-first fold (c0af43c).
		"codex add --device-auth":  "add codex --device-auth",
		"Codex Add":                "add codex",
		"claude add --device-auth": "add claude --device-auth",
		"claude add work":          "add claude work",
		"add codex":                "add codex",
		"add OpenAI a@example.com": "add codex a@example.com",
		"Add chatgpt":              "add codex",
		"add Anthropic work":       "add claude work",
		"add claude work":          "add claude work",
		// addr is the Claude browser OAuth login.
		"addr claude work":    "claude addr work",
		"addr Anthropic work": "claude addr work",
		"addr":                "addr",
		// reset <provider> is <provider> reset (§46.10, §46.11), and nothing
		// else moves: `sr reset <email>` stays the older Codex verb.
		"reset claude held --dry-run": "claude reset held --dry-run",
		"reset Anthropic held":        "claude reset held",
		"reset codex a@example.com":   "codex reset a@example.com",
		"reset OpenAI a@example.com":  "codex reset a@example.com",
		"reset chatgpt":               "codex reset",
		"reset":                       "reset",
		"reset a@example.com":         "reset a@example.com",
		"reset --dry-run claude held": "reset --dry-run claude held",
		"claude reset held":           "claude reset held",
		"reset held":                  "reset held",
		// Every Codex add is the one browser OAuth login, so addr is add.
		"codex addr --email a@example.com": "add codex --email a@example.com",
		"addr codex":                       "add codex",
		"addr OpenAI --device-auth":        "add codex --device-auth",
		"addr chatgpt":                     "add codex",
		// The bare verbs are the Codex account commands, said provider first
		// or with the provider word after them.
		"codex list":                  "list",
		"codex ls --ids":              "ls --ids",
		"codex remove a@example.com":  "remove a@example.com",
		"codex rm a@example.com":      "rm a@example.com",
		"codex switch a@example.com":  "switch a@example.com",
		"codex use":                   "use",
		"codex pick":                  "pick",
		"codex import":                "import",
		"codex trace a@example.com":   "trace a@example.com",
		"codex usage 7":               "usage 7",
		"codex status --json":         "status --json",
		"list codex":                  "list",
		"remove OpenAI a@example.com": "remove a@example.com",
		"usage chatgpt 7":             "usage 7",
		"codex list codex":            "list",
		// A Claude word after a bare verb is the Claude command.
		"remove claude work":   "claude remove work",
		"rm Anthropic work":    "claude rm work",
		"switch claude work":   "claude switch work",
		"use claude":           "claude use",
		"list claude":          "claude list",
		"ls anthropic":         "claude ls",
		"pick claude":          "claude pick",
		"status claude":        "claude status",
		"trace claude":         "trace claude",
		"import claude":        "import claude",
		"remove a@example.com": "remove a@example.com",
		// The vendor aliases in the provider slot stay retired spellings
		// (sr_retired.go), and the real Codex CLI keeps its own words.
		"openai add":       "openai add",
		"openai list":      "openai list",
		"anthropic add w":  "anthropic add w",
		"codex login":      "codex login",
		"codex logout":     "codex logout",
		"codex exec hello": "codex exec hello",
		"codex -- list":    "codex -- list",
		"codex move w":     "codex move w",
		"codex":            "codex",
		// One email alone is the account's view; more words are a prompt.
		"codex a@example.com":     "a@example.com",
		"codex a@example.com why": "codex a@example.com why",
		// The retired scope words are left to their pointers.
		"remove local claude work": "remove local claude work",
		"add local codex":          "add local codex",
	} {
		args := strings.Fields(input)
		before := strings.Join(args, " ")
		got := mustFold(t, args)
		if strings.Join(got, " ") != want {
			t.Errorf("%q folded to %q, want %q", input, strings.Join(got, " "), want)
		}
		if again := strings.Join(mustFold(t, got), " "); again != want {
			t.Errorf("%q: a second fold moved %q to %q", input, want, again)
		}
		if strings.Join(args, " ") != before {
			t.Errorf("%q: the fold mutated the caller's arguments", input)
		}
	}
}

// The refusal under `sr codex` lists the Codex account commands, and each it
// names is one: `sr codex <name>` folds out to it or is answered there. Every
// verb of the fold and of codexAccountCommands is named, so a verb added to
// either table reaches the refusal with no other edit. The words it refuses
// are none of them, and not the real Codex CLI's either.
func TestCodexLauncherRefusalNamesTheAccountCommands(t *testing.T) {
	names := codexAccountVerbNames()
	if len(names) == 0 || len(codexWordsWithNoCodexMeaning) == 0 || len(codexAccountCommands()) == 0 {
		t.Fatal("a table is empty, so this test checks nothing")
	}
	for _, name := range names {
		if folded := mustFold(t, []string{"codex", name}); folded[0] == "codex" && !isCodexAccountCommand(folded) {
			t.Errorf("the refusal names %q, but `sr codex %s` is neither folded nor answered", name, name)
		}
	}
	refusal := codexLauncher("sr", []string{"codex", "move"})
	if refusal == nil {
		t.Fatal("sr codex move was not refused")
	}
	listed := strings.Split(strings.TrimSuffix(strings.SplitN(strings.SplitN(refusal.Error(), "(those are: ", 2)[1], ")", 2)[0], "."), ", ")
	wantListed := []string{codexAddWords[0]}
	for _, verb := range codexBareAccountVerbs {
		wantListed = append(wantListed, verb[0])
	}
	for _, command := range codexAccountCommands() {
		wantListed = append(wantListed, command.verb)
	}
	if strings.Join(listed, ", ") != strings.Join(wantListed, ", ") {
		t.Errorf("the refusal lists %v, want every verb of the fold and the table: %v", listed, wantListed)
	}
	for word := range codexWordsWithNoCodexMeaning {
		args := []string{"codex", word}
		if isKnownCodexCommand(word) {
			t.Errorf("%q is a real Codex CLI command, and the launcher refuses it", word)
		}
		if isCodexAccountCommand(args) || strings.Join(mustFold(t, args), " ") != "codex "+word {
			t.Errorf("%q is a Codex account command, and the launcher refuses it", word)
		}
	}
}

// codexAccountUsage is generated from the table codexAccount and
// isCodexAccountCommand read, under the program typed, and for sr it is the
// line it always was.
func TestCodexAccountUsageIsTheTable(t *testing.T) {
	const sr = "sr codex isolation-check [--json] [--retiring-state-dir PATH] [--allow-shared-active ACCOUNT]..., " +
		"sr codex migrate-isolation [--device-auth], sr codex enroll-isolated --retiring-state-dir PATH [--device-auth] " +
		"[--only ACCOUNT]..., sr codex attest-legacy [--state-dir PATH] [--dry-run] [--only ACCOUNT]..., sr codex reset <name|email>, " +
		"or sr codex first [<name|email>] [--until roll|empty|TIME] [--off]"
	if got := codexAccountUsage("sr"); got != sr {
		t.Errorf("sr usage:\n%s\nwant\n%s", got, sr)
	}
	cx := codexAccountUsage("cx")
	if len(codexAccountCommands()) == 0 {
		t.Fatal("the table is empty, so this test checks nothing")
	}
	for _, command := range codexAccountCommands() {
		if !strings.Contains(cx, "cx codex "+command.verb+" ") {
			t.Errorf("cx usage lacks %q: %s", command.verb, cx)
		}
		if !isCodexAccountCommand([]string{"codex", command.verb}) {
			t.Errorf("%q is in the table but not an account command", command.verb)
		}
	}
	if strings.Contains(cx, "sr ") {
		t.Errorf("cx usage names sr: %s", cx)
	}
	err := srRunner{program: "cx"}.codexAccount(t.Context(), []string{"bogus"})
	if err == nil || !strings.Contains(err.Error(), "usage: "+cx) {
		t.Errorf("cx codexAccount bogus: %v", err)
	}
}

// Every word the real Codex CLI knows stays the CLI's (PATCHES §22): no
// account verb that `sr codex <verb>` folds away may be one of them.
func TestFoldAccountGrammarLeavesCodexCLIWordsAlone(t *testing.T) {
	words := append([]string{}, codexAddWords...)
	for _, verb := range codexBareAccountVerbs {
		words = append(words, verb...)
	}
	if len(codexAddWords) == 0 || len(codexBareAccountVerbs) == 0 {
		t.Fatal("a table is empty, so this test checks nothing")
	}
	for _, verb := range words {
		if isKnownCodexCommand(verb) {
			t.Errorf("`codex %s` is a real Codex CLI command, and the fold takes it", verb)
		}
		if folded := mustFold(t, []string{"codex", verb}); folded[0] == "codex" {
			t.Errorf("`codex %s` is in the fold's table, and the fold leaves it", verb)
		}
	}
}

// mustFold is foldAccountGrammar for a spelling that names one provider.
func mustFold(t *testing.T, args []string) []string {
	t.Helper()
	folded, err := foldAccountGrammar("sr", args)
	if err != nil {
		t.Fatalf("%q: %v", args, err)
	}
	return folded
}

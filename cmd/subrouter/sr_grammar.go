package main

import "strings"

// The account grammar's one fold (PATCHES §22, §46.11, §136).
//
// Provider first always works: `sr <provider> <verb>`. Several verb-first
// spellings with a provider word mean the same command, and the owner's rule
// is to FOLD them into the form the dispatch reads, never to refuse them.
// foldAccountGrammar is the only place a provider word moves. runForProgram,
// srRunner.run (which is how `cx` reaches it) and the login-session gate all
// call it, so the three cannot disagree on what a spelling means.

// foldAccountGrammar rewrites a verb-first or provider-first spelling of an
// account command into the form the dispatch reads, on the lower-cased first
// two words:
//
//	codex add …                  ->  add codex …
//	claude add …                 ->  add claude …
//	addr claude|anthropic …      ->  claude addr …
//	reset <provider> …           ->  <provider> reset …
//
// Anything else is returned as it came. The fold is idempotent: it repeats
// until nothing moves, and every step lands on a form no rule reads. It never
// changes the caller's slice.
func foldAccountGrammar(args []string) []string {
	for {
		next, moved := foldAccountGrammarOnce(args)
		if !moved {
			return args
		}
		args = next
	}
}

func foldAccountGrammarOnce(args []string) ([]string, bool) {
	if len(args) < 2 {
		return args, false
	}
	first, second := strings.ToLower(args[0]), strings.ToLower(args[1])
	rest := args[2:]
	with := func(head ...string) []string { return append(head, rest...) }
	switch {
	case first == "codex" && second == "add":
		return with("add", "codex"), true
	case first == "claude" && second == "add":
		return with("add", "claude"), true
	case first == "addr" && claudeProviderWords[second]:
		return with("claude", "addr"), true
	case first == "reset" && claudeProviderWords[second]:
		return with("claude", "reset"), true
	case first == "reset" && codexProviderWords[second]:
		return with("codex", "reset"), true
	}
	return args, false
}

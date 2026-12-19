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

// codexBareAccountVerbs are the Codex account commands spelled bare (`sr
// list`). `sr codex <verb>` folds to the bare verb; so does `sr <verb> codex`,
// which used to read the provider word as an account selector.
var codexBareAccountVerbs = map[string]bool{
	"list": true, "ls": true, "remove": true, "rm": true, "switch": true, "use": true,
	"pick": true, "import": true, "trace": true, "usage": true, "status": true,
}

// claudeVerbFirstVerbs fold `sr <verb> claude …` into `sr claude <verb> …`.
// Read bare, `sr remove claude work` took "claude" for a Codex account
// selector, matched it as a substring of a Codex login and removed that record.
var claudeVerbFirstVerbs = map[string]bool{
	"list": true, "ls": true, "remove": true, "rm": true, "switch": true, "use": true,
	"pick": true, "status": true,
}

// foldAccountGrammar rewrites a verb-first or provider-first spelling of an
// account command into the form the dispatch reads, on the lower-cased first
// two words:
//
//	codex add|addr …, addr codex|openai|chatgpt …  ->  add codex …
//	claude add …                                   ->  add claude …
//	addr claude|anthropic …                        ->  claude addr …
//	reset <provider> …                             ->  <provider> reset …
//	codex <bare verb> …                            ->  <bare verb> …
//	<bare verb> codex|openai|chatgpt …             ->  <bare verb> …
//	<claude verb> claude|anthropic …               ->  claude <claude verb> …
//
// Every Codex add is the same browser OAuth login with a refresh token, so
// `addr` on Codex is `add`. Anything else is returned as it came. The fold is
// idempotent: it repeats until nothing moves (`codex list codex` takes two
// steps), and every step shortens the arguments or lands on a form no rule
// reads. It never changes the caller's slice.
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
	case first == "codex" && (second == "add" || second == "addr"),
		first == "addr" && codexProviderWords[second]:
		return with("add", "codex"), true
	case first == "claude" && second == "add":
		return with("add", "claude"), true
	case first == "addr" && claudeProviderWords[second]:
		return with("claude", "addr"), true
	case first == "reset" && claudeProviderWords[second]:
		return with("claude", "reset"), true
	case first == "reset" && codexProviderWords[second]:
		return with("codex", "reset"), true
	case first == "codex" && codexBareAccountVerbs[second]:
		return with(second), true
	case codexBareAccountVerbs[first] && codexProviderWords[second]:
		return with(first), true
	case claudeVerbFirstVerbs[first] && claudeProviderWords[second]:
		return with("claude", first), true
	}
	return args, false
}

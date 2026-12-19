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
		// The vendor aliases in the provider slot stay retired spellings
		// (sr_retired.go), and the real Codex CLI keeps its own words.
		"openai add":       "openai add",
		"anthropic add w":  "anthropic add w",
		"codex login":      "codex login",
		"codex logout":     "codex logout",
		"codex exec hello": "codex exec hello",
		"codex":            "codex",
	} {
		args := strings.Fields(input)
		before := strings.Join(args, " ")
		got := foldAccountGrammar(args)
		if strings.Join(got, " ") != want {
			t.Errorf("%q folded to %q, want %q", input, strings.Join(got, " "), want)
		}
		if again := strings.Join(foldAccountGrammar(got), " "); again != want {
			t.Errorf("%q: a second fold moved %q to %q", input, want, again)
		}
		if strings.Join(args, " ") != before {
			t.Errorf("%q: the fold mutated the caller's arguments", input)
		}
	}
}

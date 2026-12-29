package main

import (
	"slices"
	"strings"
	"testing"
)

// The grammar as a table: which command a line is, and what stands after its words. A provider goes before the verb or behind it, by
// each of its names and in any case, and a line that is no command stays an agent's.
func TestAProviderStandsBeforeTheVerbOrBehindIt(t *testing.T) {
	for typed, want := range map[string]string{
		"codex add --device-auth": "codex add|--device-auth", "Codex Add": "codex add|", "add OpenAI a@example.com": "codex add|a@example.com",
		"codex addr --email a@example.com": "codex add|--email a@example.com", "addr chatgpt": "codex add|",
		"claude add work": "claude add|work", "add Anthropic work": "claude add|work", "claude ADD work": "claude add|work",
		"addr claude work": "claude addr|work", "add moonshot work": "kimi add|work", "add xai": "grok add|",
		// sr reset EMAIL is the older Codex command, and only a provider beside it makes it another.
		"reset claude held --dry-run": "claude reset|held --dry-run", "reset OpenAI a@example.com": "codex reset|a@example.com",
		"reset a@example.com": "reset|a@example.com", "reset --dry-run claude held": "reset|--dry-run claude held",
		"codex ls --ids": "list|--ids", "list codex": "list|", "usage chatgpt 7": "usage|7", "codex status --json": "status|--json",
		"codex switch a@example.com": "switch|a@example.com", "codex import": "import|", "trace codex a@example.com": "trace|a@example.com",
		// The bare removal takes any provider's account. With codex said, it is a Codex account alone.
		"remove a@example.com": "remove|a@example.com", "codex rm a@example.com": "codex remove|a@example.com",
		"remove OpenAI a@example.com": "codex remove|a@example.com", "rm Anthropic work": "claude remove|work",
		"use claude": "claude switch|", "status claude": "claude list|", "trace claude": "trace|claude",
		// Upstream's sr server and sr remote.
		"server list": "box|", "remote -v": "box|", "server add home --url https://x": "box add|home --url https://x", "remote rm home": "box remove|home",
		"server status home": "box status|home", "server up": "daemon start|", "server down": "daemon stop|", "server login home": "server login|home",
		"boxes rm home": "box remove|home", "tenants keys add x": "tenant key create|x",
		// The real Codex's words, prompts, and an email that is alone or is not.
		"codex login": "codex|login", "codex exec hello": "codex|exec hello", "codex -- list": "codex|-- list", "codex move w": "codex|move w",
		"codex a@example.com": "@|a@example.com", "codex a@example.com why": "codex|a@example.com why", "a@example.com": "@|a@example.com",
		"claude work --help": "claude|work --help",
		// sr login signs in at cmux.com: a sign-in at a company is never started for `sr login claude`.
		"login claude": "login|claude", "login kimi work": "login|kimi work", "logout codex": "logout|codex",
	} {
		c, rest := find("sr", strings.Fields(typed))
		if c == nil || c.words+"|"+strings.Join(rest, " ") != want {
			t.Errorf("sr %s is %+v with %q, want %s", typed, c, rest, want)
		}
	}
	// One word of a shell can hold a whole prompt.
	if c, rest := find("sr", []string{"codex", "reset the clock"}); c != index["codex"] || len(rest) != 1 {
		t.Errorf("a prompt is %+v with %q", c, rest)
	}
	if c, _ := find("sr", []string{""}); c != nil {
		t.Errorf("a blank word is %+v", c)
	}
}

// Every word that the real Codex knows stays Codex's.
func TestNoCommandTakesAWordOfTheRealCodex(t *testing.T) {
	for words := range index {
		if verb, ok := strings.CutPrefix(words, "codex "); ok && isKnownCodexCommand(verb) {
			t.Errorf("sr %s is a command of the real Codex too", words)
		}
	}
	if !slices.Contains(nextWords("codex"), "add") {
		t.Fatal("no command stands under sr codex, so this test checks nothing")
	}
}

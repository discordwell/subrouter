package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/agents/claude"
)

// The code of a sign-in is seen as it is pasted. Claude Code (2.1.358) turns the terminal's echo off and draws what is typed itself,
// but not into a pipe, and sr gave it one. The owner, 2026-12-31: "I just don't see anything! I should see the code that I'm pasting".
func TestThePastedCodeOfASignInIsSeen(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	installScriptedClaudeCLI(t, home, `  if [ "$3" = --help ]; then exit 0; fi
  stty -echo
  printf 'Paste code here if prompted > '
  read -r code
  if [ -t 1 ]; then printf '%s\nFinishing sign-in\n' "$code"; fi
  stty echo
  printf '{"claudeAiOauth":{"accessToken":"new-login","refreshToken":"r"}}' > "$CLAUDE_CONFIG_DIR/.credentials.json"
  exit 0`, "exit 1")
	at := openTerminal(t)
	if _, err := at.hand.WriteString("the-code#the-state\n"); err != nil {
		t.Fatal(err)
	}
	store := claude.Store{Dir: filepath.Join(home, ".subrouter", "codex")}
	if err := (claudeRunner{store: store, in: at.screen, out: at.screen, errOut: at.screen}).addOAuth(t.Context(), "work"); err != nil {
		t.Fatalf("%v\n%s", err, at.seen.String())
	}
	eventually(t, "the code is seen, and that it was taken", func() bool { return strings.Contains(at.seen.String(), "> the-code#the-state\nFinishing sign-in") })
}

// What somebody at a terminal is asked once the browser is done, when it can't be told that the login belongs under the name, and that
// only a yes stores it. The net has nobody at a terminal: its story the-browser-is-signed-in-to-another-account has the plain no.
func TestASignInThatMayBeAnotherAccountNeedsAYes(t *testing.T) {
	const mine = "fifteen@example.com"
	for name, test := range map[string]struct {
		box   map[string]claude.LoginOwner
		typed string
		adds  bool
		says  string
	}{
		"nobody knows whose it was, and yes": {map[string]claude.LoginOwner{"fifteen": {}}, "y\n", true, "Is it the same one? [y/N]"},
		"nobody knows whose it was, and no":  {map[string]claude.LoginOwner{"fifteen": {}}, "n\n", false, mine},
		"Return alone is a no":               {map[string]claude.LoginOwner{"fifteen": {}}, "\n", false, "nothing was changed"},
		"it has another name already":        {map[string]claude.LoginOwner{"old": {Email: mine}}, "n\n", false, "old on box"},
		"it is the same one":                 {map[string]claude.LoginOwner{"fifteen": {Email: "Fifteen@example.com"}}, "", true, "Added"},
		"it is a new one":                    {map[string]claude.LoginOwner{"old": {Email: "old@example.com"}}, "", true, "Added"},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			installFakeClaudeCLI(t, home, mine, true)
			store := claude.Store{Dir: filepath.Join(home, ".subrouter", "codex")}
			box := serverClaudeNames{server: "box", owners: test.box}
			for held := range test.box {
				box.names = append(box.names, held)
			}
			at := openTerminal(t)
			if _, err := at.hand.WriteString(test.typed); err != nil {
				t.Fatal(err)
			}
			err := claudeRunner{store: store, in: at.screen, out: at.screen, errOut: at.screen,
				serverClaudeNames: func(context.Context, time.Duration) []serverClaudeNames { return []serverClaudeNames{box} },
			}.addOAuth(t.Context(), "fifteen")
			if profile, added := store.FindProfile("fifteen"); added != test.adds || (err == nil) != test.adds || added && profile.Owner.Email != mine {
				t.Errorf("added %v, %v:\n%s", added, err, at.seen.String())
			}
			eventually(t, fmt.Sprintf("it says %q", test.says), func() bool { return strings.Contains(at.seen.String()+fmt.Sprint(err), test.says) })
		})
	}
}

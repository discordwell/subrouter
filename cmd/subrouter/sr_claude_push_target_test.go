package main

import (
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/config"
)

// noDefaultMachine is a laptop that knows the boxes and has none of them as its default.
func noDefaultMachine(t *testing.T, boxNames ...string) *grammarMachine {
	t.Helper()
	m := newGrammarMachine(t, boxNames...)
	t.Setenv("SUBROUTER_CODEX_SERVER", "")
	config, err := cloudModeConfig()
	if err != nil {
		t.Fatal(err)
	}
	// Under Local storage the copy after an add is a no-op whatever the
	// servers, so the after-add test would pass without proving anything.
	if got := config.EffectiveCredentialSource(); got != broker.CredentialSourceLegacy {
		t.Fatalf("fixture: credential source = %v, want legacy", got)
	}
	return m
}

// requireBoxUntouched fails when a server saw any request at all.
func (m *grammarMachine) requireBoxUntouched(name, out string) {
	m.t.Helper()
	if seen := m.boxes[name].seen(); len(seen) > 0 {
		m.t.Fatalf("server %s was reached: %v\n%s", name, seen, out)
	}
}

// requireBoxOnlyRead is requireBoxUntouched for an add, which reads each
// server's Claude account names before it creates a profile (PATCHES §136):
// the box was asked that and nothing else.
func (m *grammarMachine) requireBoxOnlyRead(name, out string) {
	m.t.Helper()
	for _, request := range m.boxes[name].seen() {
		if request != "GET /_subrouter/usage-status" {
			m.t.Fatalf("server %s was sent more than the read of its account names: %v\n%s", name, m.boxes[name].seen(), out)
		}
	}
}

// Where push and move take a profile: to the box that is named, or to the only one. The owner, 2026-11-26, with two boxes and none of
// them the default: "I should be able to push to a target remote!" With several and none named nothing is guessed, and the refusal
// has each command to type. A refresh token leaves this machine, and a setup token goes as a copy.
func TestWhereAPushGoes(t *testing.T) {
	const login, token = true, false
	for name, test := range map[string]struct {
		boxes, line string
		login       bool
		names       string // the box that the environment names
		to          string // "" when it goes nowhere
		says        []string
	}{
		"a login to the box that is named":           {"home box2", "claude push work box2", login, "", "box2", []string{"MOVES"}},
		"a setup token to the box that is named":     {"home box2", "claude push work box2", token, "", "box2", nil},
		"a copy to it":                               {"home box2", "claude push work box2 --copy", token, "", "box2", nil},
		"not where the environment says":             {"home box2", "claude upload work box2", token, "home", "box2", nil},
		"a login to the only box":                    {"home", "claude push work", login, "", "home", nil},
		"a setup token to the only box":              {"home", "claude push work", token, "", "home", nil},
		"a move to the only box":                     {"home", "claude move work", login, "", "home", nil},
		"a push, and nobody says where":              {"home box2", "claude push work", login, "", "", []string{"nothing was sent", "\n  sr claude push work home", "\n  sr claude push work box2"}},
		"a copy, and nobody says where":              {"home box2", "claude push work --copy", login, "", "", []string{"\n  sr claude push work home --copy", "\n  sr claude push work box2 --copy"}},
		"a move, and nobody says where":              {"home box2", "claude move work", login, "", "", []string{"\n  sr claude move work home", "\n  sr claude move work box2"}},
		"a push where this machine is named":         {"home", "claude push work", login, "local", "", []string{"selects this machine", "\n  sr claude push work home"}},
		"a move where this machine is named":         {"home", "claude move work", login, "local", "", []string{"selects this machine", "\n  sr claude move work home"}},
		"a setup token that was just added, nowhere": {"home", "claude add new", token, "", "", nil}, // an add is no request to send anything
	} {
		t.Run(name, func(t *testing.T) {
			m := noDefaultMachine(t, strings.Fields(test.boxes)...)
			if test.login {
				m.addOAuthProfile("work")
			} else {
				m.addSetupTokenProfile("work")
			}
			t.Setenv("SUBROUTER_SERVER", test.names)
			out, err := m.run("sr", strings.Fields(test.line)...)
			if refused := test.to == "" && len(test.says) > 0; refused != (err != nil) {
				t.Fatalf("%v\n%s", err, out)
			}
			for _, says := range test.says {
				if said := fmt.Sprint(out, err); !strings.Contains(said, says) || strings.Contains(said, "server use") {
					t.Errorf("it does not say %q: %s", says, said)
				}
			}
			if test.line == "claude add new" && strings.Contains(strings.ToLower(out), "upload") {
				t.Errorf("it tried to send it:\n%s", out)
			}
			for name, box := range m.boxes {
				if _, has := box.holds("work"); has != (name == test.to) || name != test.to && len(box.deleted)+box.importsSeen() > 0 {
					t.Errorf("%s has it: %t, after %q\n%s", name, has, box.seen(), out)
				}
			}
			if _, here := m.localCredential("work"); here == (test.login && test.to != "") {
				t.Errorf("this machine still has it: %t", here)
			}
		})
	}
}

// PATCHES 51: nothing says who answers at a plain http address, so no Claude login goes there. The daemon refuses it too, and here
// it is refused before the login is read or marked.
func TestNoClaudeLoginGoesToABoxKnownByPlainHTTP(t *testing.T) {
	for _, verb := range []string{"push", "move"} {
		t.Run(verb, func(t *testing.T) {
			m := noDefaultMachine(t, "home")
			m.addOAuthProfile("work")
			boxesHere(t, config.Box{Name: "home", Address: "http://100.64.0.9:31415", AdminToken: "t"})
			boxesOutOfReach.Store(1000)
			before := m.files()
			out, err := m.run("sr", "claude", verb, "work", "home")
			if err == nil || !strings.Contains(err.Error(), "goes over https alone") || !strings.Contains(err.Error(), "sr box add home --address https://") {
				t.Fatalf("%s: %v\n%s", verb, err, out)
			}
			if !maps.Equal(before, m.files()) {
				t.Fatalf("%s changed a file here", verb)
			}
			if asked := boxesOutOfReach.Load(); asked != 1000 {
				t.Fatalf("%s asked the daemon to reach the box", verb)
			}
		})
	}
}

// resolveServer no longer reads a blank name as the default, so `--server ""`
// (an unset shell variable) deletes nothing on the default server.
func TestRemoveWithABlankServerDeletesNothing(t *testing.T) {
	m := newGrammarMachine(t, "home")
	m.boxes["home"].plant("work")
	for _, blank := range []string{"", " "} {
		_, err := m.run("sr", "claude", "remove", "work", "--server", blank)
		if err == nil || !strings.Contains(err.Error(), "--server needs the name of a box") {
			t.Fatalf("remove --server %q: %v", blank, err)
		}
	}
	if _, ok := m.boxes["home"].holds("work"); !ok {
		t.Fatal("a blank --server deleted the account on the default server")
	}
}

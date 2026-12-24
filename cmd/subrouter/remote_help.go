package main

import (
	"strings"

	"github.com/discordwell/subrouter/internal/config"
)

// knowsABox is whether config.json names a box. Where it names none, help, Tab and refusals bring up nothing that would send a
// credential off this machine (PATCHES §17). The commands work all the same: `sr box add` gives a machine its first one. A file
// that this user may not read can hold one.
func knowsABox() bool {
	settings, _, _, err := config.Load(daemonFolder())
	return err != nil || len(settings.Boxes) > 0
}

// remoteCommands is the ONE list. Both help texts and the tests key on it, so a
// command cannot be hidden from one and left visible in the other -- which is
// exactly the drift this repo has shipped before.
var remoteCommands = []string{
	// our self-hosted box
	"box", "boxes",
	"tenant", "tenants",
	// the cmux hosted vault
	"login", "logout",
	"storage",
	"team",
	"account", "accounts",
	// upstream #570: reads and sets a selected server's Claude API-key
	// credit grants, so it only ever reaches another machine.
	"key-credit", "key-credits",
}

func isRemoteCommand(name string) bool {
	name = strings.TrimSpace(strings.ToLower(name))
	for _, candidate := range remoteCommands {
		if name == candidate {
			return true
		}
	}
	return false
}

// namesRemoteSurface reports whether one help line mentions another machine.
//
// Keying on that list alone was not enough, and the gap was not
// hypothetical: on a machine without a box the help still printed
// "sr export <name> [--copy] [--server <name>]" and
// "sr remove <email> [--server <name>]", because the filter only ever looked at
// the SECOND field and both of those verbs are legitimately local. Two more
// lines (claude-aws, spend) named "the server" in their prose, and `sr` itself
// advertised "then each configured server".
//
// The vocabulary is deliberately blunt. A false positive hides one line of help
// on a machine that cannot use that line anyway; a false negative is what a
// machine of its own must not show.
func namesRemoteSurface(line string) bool {
	lower := strings.ToLower(line)
	for _, token := range []string{"--server", "<server>", "server", "remote", "tenant", "cmux", " box "} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

// stripRemoteHelp removes every help line naming one of those commands, plus the
// indented continuation lines beneath it and any section header left empty.
//
// Filtering rather than forking the help text is deliberate. Upstream rewrites
// this text often -- a second hand-maintained copy is the thing that drifts, and
// a rebase that edits the original would silently leave ours stale. A filter
// keyed on remoteCommands survives an upstream edit that a forked copy loses,
// and the test asserts the result names none of them whatever upstream does
// to the wording.
func stripRemoteHelp(text, program string) string {
	program = strings.TrimSpace(program)
	if program == "" {
		program = "subrouter"
	}
	lines := strings.Split(text, "\n")
	kept := make([]string, 0, len(lines))
	dropping := false
	for _, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		switch {
		case trimmed == "":
			dropping = false
			kept = append(kept, line)
		case strings.HasPrefix(trimmed, program+" "):
			fields := strings.Fields(trimmed)
			dropping = (len(fields) > 1 && isRemoteCommand(fields[1])) || namesRemoteSurface(trimmed)
			if !dropping {
				kept = append(kept, line)
			}
		case dropping && line != trimmed:
			// An indented continuation of a dropped command's description.
		case line != trimmed && namesRemoteSurface(trimmed):
			// A continuation of a KEPT command that still names the remote.
			// Dropped on its own so the command survives without its remote
			// sentence -- `sr` itself is the case that matters: the verb is
			// local, only its "and then each configured server" clause is not.
		default:
			dropping = false
			kept = append(kept, line)
		}
	}
	return dropEmptySections(kept)
}

// dropEmptySections removes a "Header:" line whose body filtering emptied, along
// with the blank line that followed it, so that help has no bare headings.
func dropEmptySections(lines []string) string {
	kept := make([]string, 0, len(lines))
	for i := 0; i < len(lines); i++ {
		if !isHelpSectionHeader(lines[i]) {
			kept = append(kept, lines[i])
			continue
		}
		if sectionHasBody(lines, i) {
			kept = append(kept, lines[i])
			continue
		}
		// Skip the header and the blank run beneath it.
		for i+1 < len(lines) && strings.TrimSpace(lines[i+1]) == "" {
			i++
		}
	}
	return collapseBlankRuns(kept)
}

func isHelpSectionHeader(line string) bool {
	return line != "" &&
		!strings.HasPrefix(line, " ") &&
		!strings.HasPrefix(line, "\t") &&
		strings.HasSuffix(strings.TrimRight(line, " "), ":")
}

func sectionHasBody(lines []string, header int) bool {
	for i := header + 1; i < len(lines); i++ {
		if isHelpSectionHeader(lines[i]) {
			return false
		}
		if strings.TrimSpace(lines[i]) != "" {
			return true
		}
	}
	return false
}

func collapseBlankRuns(lines []string) string {
	out := make([]string, 0, len(lines))
	blank := 0
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			blank++
			if blank > 1 {
				continue
			}
		} else {
			blank = 0
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

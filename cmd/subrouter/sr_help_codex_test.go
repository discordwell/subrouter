package main

// The help texts' Codex accounts section (PATCHES §136): usageText, which
// `sr --help` and `subrouter --help` print, and srHelp, which `cx --help`
// prints, show the Codex account commands provider first, as `sr claude help`
// shows Claude's.

import (
	"slices"
	"strings"
	"testing"
)

// codexAccountsSection is the Codex accounts section of a help text: the
// lines under its header, up to the blank line that ends it.
func codexAccountsSection(t *testing.T, name, text string) []string {
	t.Helper()
	_, after, found := strings.Cut(text, "\nCodex accounts:\n")
	if !found {
		t.Fatalf("%s has no Codex accounts section:\n%s", name, text)
	}
	section, _, _ := strings.Cut(after, "\n\n")
	return strings.Split(section, "\n")
}

// codexCommandShapes is each Codex account command as its own parser's usage
// spells it, after `<program> codex `: the help line names it so.
func codexCommandShapes(t *testing.T, program string) map[string]string {
	t.Helper()
	shapes := map[string]string{}
	for _, command := range codexAccountCommands() {
		shapes[command.verb] = command.verb + " " + command.usage
	}
	runner := srRunner{program: program}
	usageOf := func(err error, prefix string) string {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: no usage error", prefix)
		}
		shape, ok := strings.CutPrefix(err.Error(), "usage: "+program+" "+prefix)
		if !ok {
			t.Fatalf("usage error %q does not start with %q", err, "usage: "+program+" "+prefix)
		}
		shape, _, _ = strings.Cut(shape, ":")
		return shape
	}
	_, _, err := runner.parseCodexAddArgs([]string{"--no-such-option"})
	shapes["add"] = usageOf(err, "codex ")
	_, err = runner.accountListIDs([]string{"--no-such-option"})
	shapes["list"] = usageOf(err, "")
	_, err = removeTarget(program, []string{"remove"})
	shapes["remove"] = usageOf(err, "")
	return shapes
}

// Every command the Codex accounts section names is one the dispatch takes,
// spelled as the fold takes it: a verb of the fold's tables or of
// codexAccountCommands, which folds to a command srRunner.run answers, with
// the arguments its parser reads; or login|logout, which stay the real Codex
// CLI's. Every Codex account verb has its line, so a verb added to a table is
// missing from no help, and the bare spellings are the fold's bare verbs.
func TestHelpNamesOnlyCodexAccountCommandsThatExist(t *testing.T) {
	isolateGate(t)
	unlockRemoteGateForTest(t)
	var bareVerbs []string
	for _, verb := range codexBareAccountVerbs {
		bareVerbs = append(bareVerbs, verb[0])
	}
	slices.Sort(bareVerbs)
	if len(bareVerbs) == 0 || len(codexAccountVerbNames()) == 0 {
		t.Fatal("a Codex verb table is empty")
	}
	for _, program := range []string{"sr", "subrouter"} {
		shapes := codexCommandShapes(t, program)
		texts := map[string]string{program + " --help": usageText(program)}
		if program == "sr" {
			texts["cx --help"] = srHelp
		}
		for name, text := range texts {
			named := map[string]bool{}
			bare := false
			for _, line := range codexAccountsSection(t, name, text) {
				fields := strings.Fields(line)
				if !strings.HasPrefix(line, "  "+program+" ") || len(fields) < 2 {
					continue // a description
				}
				if fields[1] != "codex" {
					words := strings.Split(fields[1], "|")
					slices.Sort(words)
					if !slices.Equal(words, bareVerbs) {
						t.Errorf("%s: the bare spellings %q are not the fold's bare verbs %q", name, words, bareVerbs)
					}
					bare = true
					continue
				}
				if len(fields) < 3 {
					t.Errorf("%s: %q names no verb", name, line)
					continue
				}
				for _, verb := range strings.Split(fields[2], "|") {
					named[verb] = true
					folded, err := foldAccountGrammar(program, []string{"codex", verb})
					switch {
					case err != nil:
						t.Errorf("%s: the fold refuses `%s codex %s`: %v", name, program, verb, err)
					case verb == "login" || verb == "logout":
						if !isKnownCodexCommand(verb) || isCodexVerb(verb) || !slices.Equal(folded, []string{"codex", verb}) {
							t.Errorf("%s: `%s codex %s` is not the real Codex CLI's: folds to %q", name, program, verb, folded)
						}
					case !isCodexVerb(verb):
						t.Errorf("%s: names `%s codex %s`, a verb no Codex table holds", name, program, verb)
					case !isCodexAccountCommand(folded) && !isDirectSRCommand(folded[0]):
						t.Errorf("%s: `%s codex %s` folds to %q, which the dispatch does not take", name, program, verb, folded)
					}
				}
				// The command, then its description when it fits beside it.
				if want, ok := shapes[fields[2]]; ok {
					rest, described := strings.CutPrefix(strings.Join(fields[2:], " "), want+" ")
					if !described && strings.Join(fields[2:], " ") != want || described && strings.ContainsAny(rest[:1], "[<-") {
						t.Errorf("%s: %q, want the parser's `%s codex %s`", name, strings.TrimSpace(line), program, want)
					}
				}
			}
			for _, verb := range codexAccountVerbNames() {
				if !named[verb] {
					t.Errorf("%s has no line for `%s codex %s`", name, program, verb)
				}
			}
			if !named["login"] || !named["logout"] || !bare {
				t.Errorf("%s lacks login|logout or the bare spellings", name)
			}
		}
	}
}

// The section reads the same in each help on each machine, laid out for the
// program typed, through the commands that print it: on a machine with
// remote.key its server line shows, and on one without it nothing names a
// server (PATCHES 17). No help shows the add pinned by --email as the way to
// add, nor the bare Codex lines the section replaced.
func TestCodexAccountsHelpOnKeyedAndKeylessMachines(t *testing.T) {
	sections := map[string][]string{
		"sr": {
			"  sr codex add [<email>] [--device-auth]",
			"                        Sign an account in to the pool with a browser login of",
			"                        Your own ~/.codex is not touched",
			"  sr codex list [--ids] List the stored accounts and API keys; --ids adds",
			"                        exact identifiers",
			"  sr codex remove <account>",
			// A switch takes out of serving only a login the pool served
			// (internal/accounts SwitchActiveStored); an API key keeps serving.
			"  sr codex switch [<email>]",
			"                        If the pool was serving the account's login, it no",
			"                        longer does; an API key keeps serving. With no email",
			"                        it shows the accounts and asks which",
			"  sr codex reset <name|email>",
			"                        sr reset codex <name|email>). It asks first when the",
			"  sr codex login|logout The Codex CLI's own login and logout, on your ~/.codex,",
			"                        never the pool. Any other word after sr codex starts Codex",
			"  sr list|status|remove|switch|pick|import|trace|usage",
		},
		"subrouter": {
			"  subrouter codex add [<email>] [--device-auth]",
			"                               Sign an account in to the pool with a browser login of",
			"                               Your own ~/.codex is not touched",
			"  subrouter codex list [--ids] List the stored accounts and API keys; --ids adds",
			"                               exact identifiers",
			"  subrouter codex remove <account>",
			"  subrouter codex switch [<email>]",
			"                               If the pool was serving the account's login, it no",
			"                               longer does; an API key keeps serving. With no email",
			"                               it shows the accounts and asks which",
			"  subrouter codex reset <name|email>",
			"                               subrouter reset codex <name|email>). It asks first when the",
			"  subrouter codex login|logout The Codex CLI's own login and logout, on your ~/.codex,",
			"                               never the pool. Any other word after subrouter codex starts Codex",
			"  subrouter list|status|remove|switch|pick|import|trace|usage",
		},
	}
	keyedLine := map[string]string{
		"sr":        "                        With SUBROUTER_CODEX_SERVER=<box> the account is added there",
		"subrouter": "                               With SUBROUTER_CODEX_SERVER=<box> the account is added there",
	}
	for _, keyed := range []bool{true, false} {
		var m *grammarMachine
		if keyed {
			m = newGrammarMachine(t, true, "home")
		} else {
			m = newGrammarMachine(t, false)
		}
		for _, tc := range []struct{ name, program string }{
			{"sr --help", "sr"}, {"subrouter --help", "subrouter"}, {"cx --help", "sr"},
		} {
			var out string
			var err error
			if tc.name == "cx --help" {
				out, err = m.runCX("--help")
			} else {
				out, err = m.run(tc.program, "--help")
			}
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			section := codexAccountsSection(t, tc.name, out)
			for _, want := range sections[tc.program] {
				if !slices.Contains(section, want) {
					t.Errorf("keyed=%v %s lacks the line %q:\n%s", keyed, tc.name, want, strings.Join(section, "\n"))
				}
			}
			if got := slices.Contains(section, keyedLine[tc.program]); got != keyed {
				t.Errorf("keyed=%v %s: the server line shows = %v", keyed, tc.name, got)
			}
			if !keyed {
				for _, line := range section {
					if namesRemoteSurface(line) {
						t.Errorf("keyless %s names a server: %q", tc.name, line)
					}
				}
			}
			for _, line := range strings.Split(out, "\n") {
				fields := strings.Fields(line)
				if !strings.HasPrefix(line, "  "+tc.program+" ") || len(fields) < 2 {
					continue
				}
				if fields[1] == "add" && strings.Contains(line, "--email") {
					t.Errorf("keyed=%v %s shows the add pinned by --email: %q", keyed, tc.name, line)
				}
				switch fields[1] {
				case "import", "list", "switch", "remove", "pick", "trace", "usage":
					t.Errorf("keyed=%v %s still has the bare line %q", keyed, tc.name, line)
				}
			}
		}
	}
}

// `sr --help` and `subrouter --help` name `completion` (PATCHES §136), and
// the first word offers it because that help names it. `cx --help` does not
// name it, and cx's typo help does not offer it: cx does not dispatch it.
func TestHelpNamesCompletionWhereItIsDispatched(t *testing.T) {
	for _, keyed := range []bool{true, false} {
		var m *grammarMachine
		if keyed {
			m = newGrammarMachine(t, true, "home")
		} else {
			m = newGrammarMachine(t, false)
		}
		for _, program := range []string{"sr", "subrouter"} {
			out, err := m.run(program, "--help")
			if err != nil {
				t.Fatalf("%s --help: %v", program, err)
			}
			want := "\n  " + program + " completion zsh|bash\n" +
				strings.Repeat(" ", srHelpColumn+len(program)-len("sr")) + "Print a tab-completion script for zsh or bash\n"
			if !strings.Contains(out, want) {
				t.Errorf("keyed=%v %s --help lacks %q:\n%s", keyed, program, want, out)
			}
		}
		out, err := m.runCX("--help")
		if err != nil {
			t.Fatalf("cx --help: %v", err)
		}
		if strings.Contains(out, "completion") {
			t.Errorf("keyed=%v cx --help names completion, which cx does not dispatch", keyed)
		}
		if got := m.complete("comp"); !slices.Equal(got, []string{"completion"}) {
			t.Errorf("keyed=%v sr __complete comp = %q", keyed, got)
		}
		if _, err := m.runCX("completoin"); err == nil || strings.Contains(err.Error(), "Did you mean") {
			t.Errorf("keyed=%v cx completoin: %v", keyed, err)
		}
	}
}

// `sr claude help` names --new and the question it skips (PATCHES §136): a
// Claude add whose new name is one character from an existing account asks
// "Did you mean ...?", and off a terminal refuses with "add --new", which no
// help named. With remote.key the question also comes for a name that differs
// from a server's account only in letter case, and the entry says so; without
// the key no line names a server (PATCHES 17), and a case-only match is this
// machine's profile, which the add signs in again with no question.
func TestClaudeHelpNamesNewAndTheQuestionItSkips(t *testing.T) {
	entry := "  sr claude login [name]        Same as 'sr claude addr'\n" +
		"    --new                       On add, addr or login: the name is a new account, so do not ask\n" +
		"                                \"Did you mean ...?\" when it is one character from an existing one\n"
	for _, keyed := range []bool{true, false} {
		var m *grammarMachine
		want := entry + "  sr claude list                List "
		if keyed {
			m = newGrammarMachine(t, true, "home")
			want = entry + "                                or differs only in letter case from a server's account\n" +
				"  sr claude list                List "
		} else {
			m = newGrammarMachine(t, false)
		}
		for _, program := range []string{"sr", "subrouter"} {
			out, err := m.run(program, "claude", "help")
			if err != nil {
				t.Fatalf("%s claude help: %v", program, err)
			}
			if !strings.Contains(out, want) {
				t.Errorf("keyed=%v %s claude help lacks %q:\n%s", keyed, program, want, out)
			}
		}
	}
}

// `sr codex add --help` and `-h` print the add's usage line and succeed, as
// `sr logout --help` and `sr completion --help` do, and start no login
// (PATCHES §136). They were a usage error, "flag provided but not defined:
// --help". With a server selected the server is not asked either.
func TestCodexAddHelpPrintsItsUsage(t *testing.T) {
	for _, keyed := range []bool{false, true} {
		var m *grammarMachine
		if keyed {
			m = newGrammarMachine(t, true, "home")
		} else {
			m = newGrammarMachine(t, false)
		}
		for _, tc := range []struct {
			program string
			args    []string
		}{
			{"sr", []string{"codex", "add", "--help"}},
			{"sr", []string{"codex", "add", "-h"}},
			{"sr", []string{"add", "codex", "--help"}},
			{"sr", []string{"codex", "addr", "-h"}},
			{"sr", []string{"add", "openai", "--help"}},
			{"subrouter", []string{"codex", "add", "--help"}},
		} {
			out, err := m.run(tc.program, tc.args...)
			if want := "usage: " + tc.program + " codex add [<email>] [--device-auth]\n"; err != nil || out != want {
				t.Errorf("keyed=%v %s %s: %v, printed %q; want %q", keyed, tc.program, strings.Join(tc.args, " "), err, out, want)
			}
		}
		if out, err := m.runCX("add", "codex", "-h"); err != nil || out != "usage: cx codex add [<email>] [--device-auth]\n" {
			t.Errorf("keyed=%v cx add codex -h: %v, printed %q", keyed, err, out)
		}
		if runs := m.codexInvocations(); len(runs) > 0 {
			t.Errorf("keyed=%v: a Codex login ran: %v", keyed, runs)
		}
		m.requireDaemonUntouched()
		if keyed {
			if seen := m.boxes["home"].seen(); len(seen) > 0 {
				t.Errorf("the help reached the server: %v", seen)
			}
		}
	}
}

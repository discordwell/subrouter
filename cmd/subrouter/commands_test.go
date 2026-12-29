package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/proxy"
)

// Every command, on a machine without a box and on one with: each way to type it reaches it and nothing else does, `sr help all`
// names it, --help explains it and does not run it, and Tab offers its words. The words once stood in 19 lists, and each forgot some: `sr help` left out sr config, and a machine without a box
// was told neither of sr serve nor of sr box (2026-12-28).
func TestTheTableOfCommands(t *testing.T) {
	var ran *command
	var with []string
	for _, c := range rows() {
		was := *c
		t.Cleanup(func() { *c = was })
		c.box, c.team = nil, nil
		if c.run != nil {
			c.run = func(_ srRunner, _ context.Context, args []string) error {
				ran, with = c, args
				if slices.Equal(args, []string{"--help"}) {
					return flag.ErrHelp
				}
				return nil
			}
		}
	}
	for name, boxes := range map[string][]string{"no box": nil, "a box": {"home"}} {
		t.Run(name, func(t *testing.T) {
			newGrammarMachine(t, boxes...)
			do := func(program string, args ...string) error {
				ran, with = nil, nil
				return (srRunner{program: program, in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}).run(t.Context(), args)
			}
			page := func(args ...string) string {
				var out bytes.Buffer
				r := srRunner{program: "sr", in: strings.NewReader(""), out: &out, errOut: &out}
				ran = nil
				if err := r.run(t.Context(), args); err != nil {
					t.Errorf("sr %s: %v", strings.Join(args, " "), err)
				}
				return out.String()
			}
			index["help"].run = srRunner.help
			everyCommand, everyDay := page("help", "all"), page("help")
			for _, c := range rows() {
				program, given := "sr", []string{}
				if c.args != "" || c.is(launch) {
					given = []string{"x"}
				}
				for _, typed := range c.spellings() {
					words := strings.Fields(typed)
					switch {
					case typed == "@":
						words, given = nil, []string{"a@example.com"}
					case len(words) > 0 && words[0] == "subrouter":
						program, words = words[0], words[1:]
					}
					err := do(program, append(slices.Clone(words), given...)...)
					var gone refusedCommand
					switch {
					case c.gone != "":
						if !errors.As(err, &gone) || !strings.HasPrefix(err.Error(), "`sr "+typed+"` is gone") || !strings.Contains(err.Error(), c.gone) || commandExit(io.Discard, "", err) != 2 {
							t.Errorf("sr %s: %v", typed, err)
						}
					case c.words == "help":
					case c.run != nil && (err != nil || ran != c || !slices.Equal(with, given)):
						t.Errorf("%s %s: %v, and it reaches %+v with %q", program, typed, err, ran, with)
					}
				}
				words := strings.Fields(strings.TrimPrefix(c.words, "subrouter "))
				if c.gone != "" || c.is(hidden) {
					continue
				}
				line := "\n  " + strings.TrimSpace("sr "+strings.Join(words, " ")) + " "
				if program == "subrouter" {
					line = "\n  subrouter " + words[0] + " "
				}
				if named := strings.Contains(strings.ReplaceAll(everyCommand, "\n", " \n"), line); named != c.shown() || c.about == "" {
					t.Errorf("sr help all names sr %s: %t", c.words, named)
				}
				if c.is(daily) && !strings.Contains(strings.ReplaceAll(everyDay, "\n", " \n"), line) {
					t.Errorf("sr help does not name sr %s", c.words)
				}
				if c.words != "" && c.words != "codex" && program == "sr" { // Codex explains itself
					for _, help := range []string{"--help", "-help"} {
						said := page(append(slices.Clone(words), help)...)
						if !strings.Contains(said, c.about) || ran != nil && !c.is(ownFlags) {
							t.Errorf("sr %s %s runs it, or says\n%s", c.words, help, said)
						}
					}
					for i := range words {
						offered := completionCandidates(words[:i], "")
						if whole := i == len(words)-1; slices.Contains(offered, words[i]) != c.shown() && (whole || c.shown()) {
							t.Errorf("Tab after %q offers %q", words[:i], offered)
						}
					}
				}
				if len(c.below()) > 0 && !c.is(launch) && c.args == "" {
					if err := do("sr", append(slices.Clone(words), "no-such-word")...); err == nil || ran != nil {
						t.Errorf("sr %s no-such-word: %v, and it reaches %+v", c.words, err, ran)
					}
				}
			}
			if err := do("sr", "no-such-word"); err == nil || ran != nil {
				t.Errorf("sr no-such-word: %v, and it reaches %+v", err, ran)
			}
		})
	}
}

// typedOut is a row as somebody types it on the machine of seedEndedSessionHome.
func typedOut(c *command) []string {
	who := "a@example.com"
	if strings.HasPrefix(c.words, "claude ") {
		who = "other"
	}
	places := strings.NewReplacer("[", "", "]", "", "<account>|<chat>", who, "<account>", who, "<email>", who, "hosted|team|local|legacy", "local")
	return strings.Fields(strings.TrimPrefix(c.words, "@") + " " + places.Replace(c.args))
}

// Every command that starts nothing, the hidden ones too, on a machine with an account. A row that gets no store looks for its accounts
// in the folder where it is typed: it finds none, and leaves a file there. `sr why <email>` did (2026-12-29).
func TestEveryCommandKnowsTheAccountsOfThisMachine(t *testing.T) {
	for _, c := range rows() {
		if c.run == nil || c.is(launch|ownFlags) || slices.Contains([]string{"agent", "login", "setup", "update"}, c.words) {
			continue // starts an agent, a service or a browser
		}
		t.Run(c.words, func(t *testing.T) {
			seedEndedSessionHome(t)
			t.Chdir(t.TempDir())
			err := (srRunner{program: "sr", in: strings.NewReader(""), out: io.Discard, errOut: io.Discard, client: http.DefaultClient}).run(t.Context(), typedOut(c))
			if left, _ := filepath.Glob("*"); len(left) > 0 {
				t.Errorf("sr %s leaves %q in the current folder: %v", strings.Join(typedOut(c), " "), left, err)
			}
		})
	}
}

// Every command in a shell whose macOS login has ended, beside a daemon that is installed. The mark loggedOut lets a row run there,
// and what has it may start nothing and change no file: what stops half-way, or the daemon that it stops, cannot be mended from there.
func TestNoCommandActsAfterTheLoginHasEnded(t *testing.T) {
	nothing, err := os.Open(os.DevNull) // the status line of Claude Code reads it to its end
	if err != nil {
		t.Fatal(err)
	}
	was := os.Stdin
	t.Cleanup(func() { os.Stdin = was; _ = nothing.Close() })
	os.Stdin = nothing
	for _, c := range rows() {
		if c.run == nil {
			continue
		}
		t.Run(c.words, func(t *testing.T) {
			home := seedEndedSessionHome(t)
			endLoginSession(t)
			putFile(t, userSystemdUnitPath(home), "")
			putFile(t, launchAgentPath(home, defaultDaemonLabel), "")
			for _, program := range []string{"systemctl", "launchctl", "claude", "codex", "open", "xdg-open"} {
				path := filepath.Join(os.Getenv("PATH"), program)
				putFile(t, path, "#!/bin/sh\necho \"$0 $*\" >> '"+home+"/started'\n")
				if err := os.Chmod(path, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if c.is(launch|daemonLog) && !c.is(hidden) { // an agent, or a service that would not end
				was := c.run
				t.Cleanup(func() { c.run = was })
				c.run = func(srRunner, context.Context, []string) error { putFile(t, home+"/started", c.words); return nil }
			}
			before := snapshotTree(t, home)
			err := (srRunner{program: "sr", in: strings.NewReader(""), out: io.Discard, errOut: io.Discard, client: http.DefaultClient}).run(t.Context(), typedOut(c))
			if after := snapshotTree(t, home); !equalTrees(withoutLockFiles(before), withoutLockFiles(after)) {
				t.Errorf("sr %s: %v\n%s\n%s", strings.Join(typedOut(c), " "), err, diffTrees(before, after), after["started"])
			}
		})
	}
}

// A page names each option that its command takes, and no other: help and Tab know only what stands in the row, and some forty parsers
// read the options. Each name in the table, or in the program's source, that may be one is tried at each command.
func TestAPageNamesTheOptionsOfItsCommand(t *testing.T) {
	unnamed := []string{
		"reset --dry-run", "claude reset --dry-run", "codex reset --dry-run", // for testing, and shown nowhere (the owner, 2026-10-01)
		"claude add --login", "claude reset -y", "codex reset -y", // a second name of one that is shown
		"switch --restart-gui", "switch --no-restart-gui", "g --restart-gui", "g --no-restart-gui",
	}
	for _, option := range []string{"--token", "--setup-token", "--oauth", "--login"} { // read as for claude add, then refused or needless
		unnamed = append(unnamed, "claude addr "+option, "claude login "+option)
	}
	newGrammarMachine(t, "home")
	t.Setenv("SUBROUTER_CODEX_SERVER", "")
	r := srRunner{program: "sr", store: accounts.CodexStore{Dir: t.TempDir()}, in: strings.NewReader(""), out: io.Discard, errOut: io.Discard,
		client: &http.Client{Transport: srRoundTripFunc(func(r *http.Request) (*http.Response, error) { return nil, errors.New("no network") })}}
	var names []string
	for _, c := range rows() {
		for _, option := range c.options() {
			names = append(names, strings.TrimLeft(option.name, "-"))
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	maybeOption := regexp.MustCompile(`"--?([a-z][a-z-]*)=?"|\.(?:Bool|String|Int|Float64|Duration|Var|Func|[A-Z][a-z0-9]+Var|BoolFunc)\((?:&[\w.]+, )?"([a-z][a-z-]*)"`)
	sources, _ := filepath.Glob("*.go")
	for _, path := range sources {
		source, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range maybeOption.FindAllSubmatch(source, -1) {
			if name := string(m[1]) + string(m[2]); !strings.HasSuffix(path, "_test.go") && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	t.Chdir(t.TempDir()) // --state-dir takes the word after it for a folder, and makes it
	for _, c := range rows() {
		if c.is(launch|ownFlags) || slices.Contains([]string{"agent", "update", "rollback", "help"}, c.words) { // what they take depends on the word before it
			continue
		}
		if _, _, err := readLine("sr", append(strings.Fields(c.words), "--no-such-option")); err != nil { // it takes nothing at all
			continue
		}
		takes := func(typed ...string) bool {
			err := r.run(t.Context(), slices.Concat(strings.Fields(c.words), typed, []string{"--no-such-option"}))
			return err != nil && strings.Contains(err.Error(), "-no-such-option")
		}
		if strings.HasPrefix(c.words, "account ") {
			path := filepath.Join(t.TempDir(), "cloud.json")
			t.Setenv("SUBROUTER_CLOUD_CONFIG", path)
			if err := broker.SaveConfig(path, broker.Config{BaseURL: "http://127.0.0.1:1", AccessToken: "a", RefreshToken: "b", TeamID: "team-a"}); err != nil {
				t.Fatal(err)
			}
		}
		options := c.options()
		if !takes() {
			if len(options) > 0 {
				t.Errorf("sr %s names options and reads none", c.words)
			}
			continue
		}
		for _, name := range names {
			typed := "--" + name
			if len(name) == 1 {
				typed = "-" + name
			}
			taken := takes(typed) || takes(typed, "1") || name == "email" && takes(typed, "a@example.com")
			named := slices.ContainsFunc(options, func(o option) bool { return o.name == typed })
			if taken != named && !slices.Contains(unnamed, c.words+" "+typed) {
				t.Errorf("sr %s %s: it takes it: %t, its page names it: %t", c.words, typed, taken, named)
			}
		}
	}
}

// A word that is gone is refused by name, with what there is now, and reaches no agent as its task. The other
// words of upstream's sr server and sr remote are those of sr box and sr daemon (TestAProviderStandsBeforeTheVerbOrBehindIt).
func TestAWordThatIsGoneIsRefusedByName(t *testing.T) {
	for line, now := range map[string]string{
		"server default home": "SUBROUTER_SERVER=<box>", "remote current": "SUBROUTER_SERVER=<box>", "server sync home --yes": "sr claude move",
		"server install home": "install-systemd", "shove work": "sr claude move", "rename a b": "sr claude rename",
		"claude shove work": "sr claude move", "codex shove work": "sr claude move", "codex -m o3 host": "sr box",
		// Options of a service that did what nothing does now.
		"install-systemd --admin-token secret": "token mint",
		"install-daemon --addr 0.0.0.0:31415":  "sr config set listen",
	} {
		m := newGrammarMachine(t)
		_, err := m.run("sr", strings.Fields(line)...)
		if err == nil || !strings.Contains(err.Error(), "is gone") || !strings.Contains(err.Error(), now) || strings.Contains(err.Error(), "secret") || commandExit(io.Discard, "", err) != 2 {
			t.Errorf("sr %s: %v", line, err)
		}
		if ran := m.codexInvocations(); len(ran) > 0 || m.claudeInvocations() != "" {
			t.Errorf("sr %s started an agent: %v %s", line, ran, m.claudeInvocations())
		}
		m.requireDaemonUntouched()
	}
}

// The options of setup and the installers all came with upstream's sr, and each is still one.
func TestTheOptionsOfTheInstallersStay(t *testing.T) {
	m := newGrammarMachine(t)
	for line, options := range map[string]string{
		"setup":           "plan yes storage no-login no-install no-background no-config",
		"install-daemon":  "label install-path transcripts log-dir working-directory sr-switch-interval cx-switch-interval path install-sr-shim sr-shim-path install-cx-shim cx-shim-path force-shims start dry-run",
		"install-systemd": "service user group home addr install-path sessions transcripts sr-switch-interval cx-switch-interval extra-args start dry-run install-aliases force-shims replace-legacy",
	} {
		for _, option := range strings.Fields(options) {
			_, err := m.run("sr", line, "--"+option+"=1", "--nobody-knows-this") // so that no line of this test installs anything
			if err == nil || strings.Contains(err.Error(), "not defined: -"+option) || strings.Contains(err.Error(), "is gone") {
				t.Errorf("sr %s --%s is no option any more, and says %v", line, option, err)
			}
		}
	}
	m.requireDaemonUntouched()
}

// `sr errors yesterday` asked the daemon for the refusals of a provider of that name and said 0 errors, which reads as all is well.
func TestErrorsOfNoProviderAreNotNone(t *testing.T) {
	sandboxHostConfig(t)
	t.Setenv("SUBROUTER_STATE_DIR", "") // a folder that is named means no daemon
	var asked []string
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == proxy.ErrorEventsPath {
			asked = append(asked, r.URL.Query().Get("provider"))
		}
		_, _ = io.WriteString(w, `{"summary":{"total":0}}`)
	}))
	t.Cleanup(daemon.Close)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", daemon.URL)
	for line, provider := range map[string]string{"errors yesterday": "", "errors --provider kimi": "", "errors claude codex": "", "errors anthropic": "claude", "errors --provider codex": "codex", "error codex --since 2h": "codex"} {
		asked = nil
		err := (srRunner{program: "sr", in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}).run(t.Context(), strings.Fields(line))
		if refused := provider == ""; refused != (err != nil) || !refused && !slices.Equal(asked, []string{provider}) || refused && len(asked) > 0 {
			t.Errorf("sr %s: %v, and the daemon was asked for %q", line, err, asked)
		}
	}
}

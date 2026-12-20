package main

// A new account one character from an existing one asks first (PATCHES
// §136). On 2026-12-19 the owner signed a Claude account in under a name one
// dropped letter from the name a server held; `sr claude addr` moves a login
// to a server only when the name matches exactly (PATCHES §109), so the typo
// made a second profile of the same account, and both daemons served it.

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// The owner's names, one dropped letter apart.
const (
	serverHeldName = "alice@protocol.example"
	droppedLetter  = "alice@protcol.example"
)

// runAnswering is m.run for a person at a terminal who types answer:
// srRunner.run, which runForProgram hands every `sr claude` and `sr add` verb,
// with stdin a reader that can answer a prompt (inputIsInteractive), and
// stdout and stderr captured together.
func (m *grammarMachine) runAnswering(answer string, args ...string) (string, error) {
	m.t.Helper()
	capture, err := os.CreateTemp(m.t.TempDir(), "stdio-*")
	if err != nil {
		m.t.Fatal(err)
	}
	savedOut, savedErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = capture, capture
	func() {
		defer func() { os.Stdout, os.Stderr = savedOut, savedErr }()
		runner := srRunner{
			program: "sr", store: codexStoreForCommand(args), in: strings.NewReader(answer),
			out: capture, errOut: capture, client: &http.Client{Timeout: 30 * time.Second},
		}
		err = runner.run(context.Background(), args)
	}()
	_ = capture.Close()
	body, readErr := os.ReadFile(capture.Name())
	if readErr != nil {
		m.t.Fatal(readErr)
	}
	return string(body), err
}

// requireNoLogin is the proof that nothing was created before the question:
// since before, no browser login or setup token ran, and there is no profile
// of the typed name.
func (m *grammarMachine) requireNoLogin(before, typed, out string) {
	m.t.Helper()
	if runs := strings.TrimPrefix(m.claudeInvocations(), before); strings.Contains(runs, "auth login") || strings.Contains(runs, "setup-token") {
		m.t.Fatalf("a login ran before the question was answered:\n%s\n%s", runs, out)
	}
	m.requireNoLocalProfile(typed)
}

// The owner's case, the regression: a server holds a Claude account and the
// add names it with one letter dropped. On a terminal, Enter signs in as the
// server's name, so §109 moves the login there and no profile of the typed
// name is made; n makes the typed profile; with no terminal nothing is made.
func TestClaudeAddOneCharacterFromAServerAccountAsksFirst(t *testing.T) {
	question := fmt.Sprintf("%q is one character from %q, a Claude account on server box2.\nDid you mean %q? [Y/n] ",
		droppedLetter, serverHeldName, serverHeldName)

	t.Run("Enter signs in as the server's name", func(t *testing.T) {
		m := noDefaultMachine(t, "home", "box2")
		plantDeadCopy(m.boxes["box2"], serverHeldName)
		out, err := m.runAnswering("\n", "claude", "addr", droppedLetter)
		if err != nil {
			t.Fatalf("add: %v\n%s", err, out)
		}
		if !strings.Contains(out, question) {
			t.Fatalf("the add did not ask\n%s\nbefore the login:\n%s", question, out)
		}
		requireMovedTo(t, m, out, serverHeldName, "box2")
		m.requireNoLocalProfile(droppedLetter)
	})

	t.Run("n creates the typed profile", func(t *testing.T) {
		m := noDefaultMachine(t, "home", "box2")
		plantDeadCopy(m.boxes["box2"], serverHeldName)
		out, err := m.runAnswering("n\n", "claude", "addr", droppedLetter)
		if err != nil {
			t.Fatalf("add: %v\n%s", err, out)
		}
		if !strings.Contains(out, question+fmt.Sprintf("Creating a new profile %q.\n", droppedLetter)) {
			t.Fatalf("the add did not ask, then say it creates the typed profile:\n%s", out)
		}
		m.requireRefreshToken(droppedLetter)
		if m.boxes["box2"].sawMethod(http.MethodPost, serverAccountImportPath) {
			t.Fatalf("the login was sent to box2:\n%s", out)
		}
	})

	t.Run("no terminal refuses and creates nothing", func(t *testing.T) {
		m := noDefaultMachine(t, "home", "box2")
		plantDeadCopy(m.boxes["box2"], serverHeldName)
		before := m.claudeInvocations()
		out, err := m.run("sr", "claude", "addr", droppedLetter)
		want := fmt.Sprintf("%q is one character from %q, a Claude account on server box2; nothing was created. "+
			"If it is a new account, add --new.", droppedLetter, serverHeldName)
		if err == nil || err.Error() != want {
			t.Fatalf("got %v\nwant %s\n%s", err, want, out)
		}
		m.requireNoLogin(before, droppedLetter, out)
		if m.boxes["box2"].sawMethod(http.MethodPost, serverAccountImportPath) {
			t.Fatalf("something was sent to box2:\n%s", out)
		}
	})
}

// `sr add claude <name>` with a server selected is upstream's add to that
// server (addClaudeToServer), and `sr claude add` folds into it. It asks the
// same question before anything is created: with no terminal the add is
// refused and nothing reaches either server; on a terminal Enter carries on
// as the server's name, so the OAuth login moves to the server that holds it.
func TestClaudeAddToASelectedServerAsksFirst(t *testing.T) {
	refusal := fmt.Sprintf("%q is one character from %q, a Claude account on server box2; nothing was created. "+
		"If it is a new account, add --new.", droppedLetter, serverHeldName)
	for _, args := range [][]string{
		{"add", "claude", droppedLetter},
		{"claude", "add", droppedLetter},
		{"add", "claude", droppedLetter, "--oauth"},
	} {
		t.Run(strings.Join(args, " ")+", no terminal", func(t *testing.T) {
			m := newGrammarMachine(t, true, "home", "box2") // home is the default
			plantDeadCopy(m.boxes["box2"], serverHeldName)
			before := m.claudeInvocations()
			out, err := m.run("sr", args...)
			if err == nil || err.Error() != refusal {
				t.Fatalf("got %v\nwant %s\n%s", err, refusal, out)
			}
			m.requireNoLogin(before, droppedLetter, out)
			if len(*m.verified) > 0 {
				t.Fatalf("a setup token was read and verified: %v", *m.verified)
			}
			for _, box := range []string{"home", "box2"} {
				if m.boxes[box].sawMethod(http.MethodPost, serverAccountImportPath) {
					t.Fatalf("something was sent to %s:\n%s", box, out)
				}
			}
		})
	}

	t.Run("Enter, --oauth", func(t *testing.T) {
		m := newGrammarMachine(t, true, "home", "box2")
		plantDeadCopy(m.boxes["box2"], serverHeldName)
		out, err := m.runAnswering("\n", "add", "claude", droppedLetter, "--oauth")
		if err != nil {
			t.Fatalf("add: %v\n%s", err, out)
		}
		question := fmt.Sprintf("%q is one character from %q, a Claude account on server box2.\nDid you mean %q? [Y/n] ",
			droppedLetter, serverHeldName, serverHeldName)
		if !strings.Contains(out, question) {
			t.Fatalf("the add did not ask\n%s\nin:\n%s", question, out)
		}
		// addClaudeToServer's own line: the add took the selected server's path.
		if !strings.Contains(out, "is not copied to home.") {
			t.Fatalf("the add did not run as an add to the selected server:\n%s", out)
		}
		requireMovedTo(t, m, out, serverHeldName, "box2")
		m.requireNoLocalProfile(droppedLetter)
	})
}

// A local profile one character away: y signs that profile in again, as if
// its name had been typed; the end of input or any other answer creates
// nothing and says so; with no terminal, and with the setup token on stdin,
// the add is refused before anything is read.
func TestClaudeAddOneCharacterFromALocalProfileAsksFirst(t *testing.T) {
	question := fmt.Sprintf("%q is one character from %q, a Claude account on this machine.\nDid you mean %q? [Y/n] ",
		droppedLetter, serverHeldName, serverHeldName)
	refusal := fmt.Sprintf("%q is one character from %q, a Claude account on this machine; nothing was created. "+
		"If it is a new account, add --new.", droppedLetter, serverHeldName)

	t.Run("y signs the existing profile in again", func(t *testing.T) {
		m := newGrammarMachine(t, false)
		m.addOAuthProfile(serverHeldName)
		// The stub's login writes this access token; a re-auth must see a new one.
		writeCredentialAsClaudeCode(t, serverHeldName, "sk-ant-oat01-dead", "sk-ant-ort01-dead", time.Now().Add(-time.Hour))
		out, err := m.runAnswering("y\n", "claude", "addr", droppedLetter)
		if err != nil {
			t.Fatalf("add: %v\n%s", err, out)
		}
		if !strings.Contains(out, question) ||
			!strings.Contains(out, fmt.Sprintf("Profile %q already exists -- re-authenticating it in place.", serverHeldName)) {
			t.Fatalf("y did not sign the existing profile in again:\n%s", out)
		}
		m.requireNoLocalProfile(droppedLetter)
	})

	for _, answer := range []string{"", "maybe\n"} {
		t.Run(fmt.Sprintf("answer %q", answer), func(t *testing.T) {
			m := newGrammarMachine(t, false)
			m.addOAuthProfile(serverHeldName)
			before := m.claudeInvocations()
			out, err := m.runAnswering(answer, "claude", "addr", droppedLetter)
			want := fmt.Sprintf("nothing was created (answer y to add %q, or n to create a new profile %q)", serverHeldName, droppedLetter)
			if err == nil || err.Error() != want {
				t.Fatalf("got %v\nwant %s\n%s", err, want, out)
			}
			if m.claudeInvocations() != before {
				t.Fatalf("a login ran:\n%s", out)
			}
			m.requireNoLocalProfile(droppedLetter)
		})
	}

	for _, tc := range []struct {
		name   string
		answer string
		args   []string
	}{
		{"no terminal, addr", "", []string{"claude", "addr", droppedLetter}},
		{"no terminal, setup token", "", []string{"add", "claude", droppedLetter}},
		{"setup token on stdin", testSetupToken + "\n", []string{"claude", "add", droppedLetter, "--token", "-"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newGrammarMachine(t, false)
			m.addOAuthProfile(serverHeldName)
			before := m.claudeInvocations()
			var out string
			var err error
			if tc.answer == "" {
				out, err = m.run("sr", tc.args...)
			} else {
				out, err = m.runAnswering(tc.answer, tc.args...)
			}
			if err == nil || err.Error() != refusal {
				t.Fatalf("got %v\nwant %s\n%s", err, refusal, out)
			}
			m.requireNoLogin(before, droppedLetter, out)
			if len(*m.verified) > 0 {
				t.Fatalf("a setup token was read and verified: %v", *m.verified)
			}
		})
	}
}

// --new says the name is a new account: no question, on a terminal or not.
// On a name this machine already holds, in any case, it is an error that says
// so, since the add would sign that profile in again.
func TestClaudeAddNewSkipsTheQuestionAndRefusesAnExistingName(t *testing.T) {
	m := newGrammarMachine(t, false)
	m.addOAuthProfile(serverHeldName)
	for _, args := range [][]string{
		{"claude", "addr", droppedLetter, "--new"},
		{"add", "claude", "alice@protocl.example", "--new"},
	} {
		out, err := m.run("sr", args...)
		if err != nil {
			t.Fatalf("sr %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		if strings.Contains(out, "one character from") {
			t.Fatalf("sr %s asked:\n%s", strings.Join(args, " "), out)
		}
		m.requireLocalProfile(args[2])
	}
	for _, name := range []string{serverHeldName, strings.ToUpper(serverHeldName)} {
		_, err := m.run("sr", "claude", "addr", name, "--new")
		want := fmt.Sprintf("--new: a Claude profile named %q already exists on this machine; without --new the add signs it in again", serverHeldName)
		if err == nil || err.Error() != want {
			t.Fatalf("--new on %q: %v\nwant %s", name, err, want)
		}
	}
}

// Nothing is asked of a name that is no near miss: a numbered sibling (only
// digits differ), the name of a profile this machine holds in another case
// (the add signs it in again), a name a server holds exactly (the §109 move,
// even with a profile here and an account on another server one character
// from it), and a name two characters from every account.
func TestClaudeAddAsksNothingOfANameThatIsNoNearMiss(t *testing.T) {
	m := noDefaultMachine(t, "home", "box2")
	m.addOAuthProfile("box2")
	m.addOAuthProfile("seat3")
	m.addOAuthProfile("Work")
	writeCredentialAsClaudeCode(t, "Work", "sk-ant-oat01-dead", "sk-ant-ort01-dead", time.Now().Add(-time.Hour))
	m.addOAuthProfile("team-c")
	plantDeadCopy(m.boxes["box2"], "team-a")
	// One character from team-a, which box2 holds exactly: the add is the
	// §109 move to box2, not a new profile, and nothing is asked.
	plantDeadCopy(m.boxes["home"], "team-b")
	for _, tc := range []struct {
		name  string
		after func(t *testing.T, out string)
	}{
		{"box12", func(t *testing.T, _ string) { m.requireRefreshToken("box12") }},
		{"seat4", func(t *testing.T, _ string) { m.requireRefreshToken("seat4") }},
		{"work", func(t *testing.T, out string) {
			if !strings.Contains(out, `Profile "Work" already exists -- re-authenticating it in place.`) {
				t.Fatalf("not signed in again:\n%s", out)
			}
		}},
		{"team-a", func(t *testing.T, out string) { requireMovedTo(t, m, out, "team-a", "box2") }},
		{"seatsss", func(t *testing.T, _ string) { m.requireRefreshToken("seatsss") }},
	} {
		out, err := m.run("sr", "claude", "addr", tc.name)
		if err != nil {
			t.Fatalf("add %s: %v\n%s", tc.name, err, out)
		}
		if strings.Contains(out, "one character from") {
			t.Fatalf("add %s asked:\n%s", tc.name, out)
		}
		tc.after(t, out)
	}
}

// Several near misses: this machine's is named before a server's, and of two
// servers the first by name. A server that does not answer is not checked,
// and the add goes on.
func TestClaudeAddNamesTheNearestByMachineThenServerName(t *testing.T) {
	t.Run("this machine first", func(t *testing.T) {
		m := noDefaultMachine(t, "home", "box2")
		m.addOAuthProfile("alice@protocol.examplf")
		plantDeadCopy(m.boxes["box2"], serverHeldName)
		_, err := m.run("sr", "claude", "addr", "alice@protocol.exampl")
		if err == nil || !strings.HasPrefix(err.Error(), `"alice@protocol.exampl" is one character from "alice@protocol.examplf", a Claude account on this machine;`) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("servers by name", func(t *testing.T) {
		m := noDefaultMachine(t, "home", "box2")
		plantDeadCopy(m.boxes["home"], "alice@protocol.examplf")
		plantDeadCopy(m.boxes["box2"], serverHeldName)
		_, err := m.run("sr", "claude", "addr", "alice@protocol.exampl")
		if err == nil || !strings.HasPrefix(err.Error(), `"alice@protocol.exampl" is one character from "alice@protocol.example", a Claude account on server box2;`) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("a server that does not answer is not checked", func(t *testing.T) {
		m := noDefaultMachine(t, "home", "box2")
		plantDeadCopy(m.boxes["box2"], serverHeldName)
		m.boxes["box2"].Close()
		out, err := m.run("sr", "claude", "addr", droppedLetter)
		if err != nil {
			t.Fatalf("add: %v\n%s", err, out)
		}
		m.requireRefreshToken(droppedLetter)
	})
}

// A machine with no remote.key reads no server and names none, even with a
// servers.json whose server holds a near name (PATCHES 17).
func TestClaudeAddOnAKeylessMachineChecksOnlyThisMachine(t *testing.T) {
	m := newGrammarMachine(t, false)
	box := startGrammarBox(t, "home")
	plantDeadCopy(box, serverHeldName)
	writeServersJSON(t, fmt.Sprintf(`{"default":"home","servers":[{"name":"home","url":%q,"adminToken":"t"}]}`, box.URL))
	out, err := m.run("sr", "claude", "addr", droppedLetter)
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if seen := box.seen(); len(seen) > 0 {
		t.Fatalf("a keyless add reached the server: %v", seen)
	}
	m.requireRefreshToken(droppedLetter)
}

// A Codex pin one character from a login email this machine's pool stores:
// on a terminal y pins that email and n keeps the typed one; the end of input
// starts no login; with no terminal one warning line goes to stderr and the
// typed pin stands. The stub login signs in as fresh@example.com, so the
// pin's refusal after the login names the pin that was used.
func TestCodexAddPinOneCharacterFromAStoredLoginAsksFirst(t *testing.T) {
	const typo = "frseh@example.com"
	question := fmt.Sprintf("%q is one character from %q, a Codex account on this machine.\nDid you mean %q? [Y/n] ",
		typo, "fresh@example.com", "fresh@example.com")
	for _, tc := range []struct {
		name     string
		answer   string // "" runs with no terminal
		wantErr  string
		wantOut  string
		launches int
	}{
		{"y", "y\n", "", "Signed in again as fresh@example.com", 1},
		{"Enter", "\n", "", "Signed in again as fresh@example.com", 1},
		{"n", "n\n", "logged in as fresh@example.com, expected " + typo + "; no account was added", "", 1},
		{"end of input", "\x00", `nothing was added (answer y to sign in as "fresh@example.com", or n to keep "` + typo + `")`, "", 0},
		{"no terminal", "", "logged in as fresh@example.com, expected " + typo + "; no account was added",
			`warning: "` + typo + `" is one character from "fresh@example.com", a Codex account on this machine; the login must sign in as "` + typo + `", as typed.`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newGrammarMachine(t, false)
			m.plantCodexAccount("fresh@example.com")
			var out string
			var err error
			switch tc.answer {
			case "":
				out, err = m.run("sr", "codex", "add", typo)
			case "\x00":
				out, err = m.runAnswering("", "codex", "add", typo)
			default:
				out, err = m.runAnswering(tc.answer, "codex", "add", typo)
			}
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr) {
				t.Fatalf("got %v\nwant %q\n%s", err, tc.wantErr, out)
			}
			if tc.answer != "" && !strings.Contains(out, question) {
				t.Fatalf("no question\n%s\nin:\n%s", question, out)
			}
			if !strings.Contains(out, tc.wantOut) {
				t.Fatalf("the output does not say %q:\n%s", tc.wantOut, out)
			}
			logins := 0
			for _, run := range m.codexInvocations() {
				if strings.HasPrefix(run, "login") {
					logins++
				}
			}
			if logins != tc.launches {
				t.Fatalf("%d logins ran, want %d: %v", logins, tc.launches, m.codexInvocations())
			}
		})
	}

	// A pin that is a stored login, in any case, or two characters from one,
	// asks nothing.
	for _, pin := range []string{"FRESH@example.com", "frsh@exmple.com"} {
		m := newGrammarMachine(t, false)
		m.plantCodexAccount("fresh@example.com")
		out, _ := m.runAnswering("", "codex", "add", pin)
		if strings.Contains(out, "one character from") {
			t.Fatalf("pin %s asked:\n%s", pin, out)
		}
	}
}

// With a server selected the question is about the server's Codex accounts,
// named by login email, and says which server holds it.
func TestCodexAddPinOneCharacterFromAServerLoginAsksFirst(t *testing.T) {
	login := testCodexAuthOnPlan("fresh@example.com", "acct_fresh", "plus")
	held := []remoteServerAccount{{ID: "codex-owner-0123", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Email: "srv@example.com"}}
	question := "\"svr@example.com\" is one character from \"srv@example.com\", a Codex account on server home.\nDid you mean \"srv@example.com\"? [Y/n] "
	for _, tc := range []struct {
		answer string
		want   string
	}{
		{"y\n", "logged in as fresh@example.com, expected srv@example.com; no account was uploaded"},
		{"n\n", "logged in as fresh@example.com, expected svr@example.com; no account was uploaded"},
	} {
		runner, out := newCodexHoldingServer(t, login, held)
		runner.in = strings.NewReader(tc.answer)
		err := runner.run(context.Background(), []string{"codex", "add", "svr@example.com"})
		if err == nil || err.Error() != tc.want {
			t.Fatalf("answer %q: %v\nwant %s\n%s", tc.answer, err, tc.want, out)
		}
		if !strings.Contains(out.String(), question) {
			t.Fatalf("answer %q: no question\n%s\nin:\n%s", tc.answer, question, out)
		}
		if strings.Contains(out.String(), "codex-owner-") {
			t.Fatalf("a stored key was printed (PATCHES §87):\n%s", out)
		}
	}

	runner, out := newCodexHoldingServer(t, login, held)
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	runner.in = devNull
	if err := runner.run(context.Background(), []string{"codex", "add", "svr@example.com"}); err == nil {
		t.Fatalf("a login as another account was uploaded:\n%s", out)
	}
	if want := `warning: "svr@example.com" is one character from "srv@example.com", a Codex account on server home;`; !strings.Contains(out.String(), want) {
		t.Fatalf("no warning %q:\n%s", want, out)
	}
}

// `sr server sync` signs the server in as this machine's own accounts, emails
// the user did not type, so one that is one character from another account
// the server holds is synced as it is: no question, no warning, and Enter on
// stdin does not turn the login toward the server's account.
func TestServerSyncAsksNothingOfTheAccountsItSyncs(t *testing.T) {
	login := testCodexAuthOnPlan("fresh@example.com", "acct_fresh", "plus")
	held := []remoteServerAccount{{ID: "codex-owner-0123", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Email: "frseh@example.com"}}
	for _, args := range [][]string{
		{"server", "sync", "home", "--yes"},
		{"server", "sync", "home", "--all", "--yes"},
		{"server", "sync", "home", "--email", "fresh@example.com", "--yes"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			runner, out := newCodexHoldingServer(t, login, held)
			runner.in = strings.NewReader("\n")
			if err := runner.run(context.Background(), args); err != nil {
				t.Fatalf("sync: %v\n%s", err, out)
			}
			if strings.Contains(out.String(), "one character from") {
				t.Fatalf("sync asked about an account it was not typed:\n%s", out)
			}
			if !strings.Contains(out.String(), "Added Codex account fresh@example.com (Plus ($20)) to server home.") {
				t.Fatalf("sync did not add this machine's account:\n%s", out)
			}
		})
	}
}

// A name a server holds in another case is a near-duplicate, as one a
// character away is (PATCHES §136). §109 moves a login only on the exact
// name, so `sr claude addr Alice` against a server's `alice` asked nothing and
// made a local twin of the server's account: the owner's mistake again. It
// now asks the same question, saying how the names differ; Enter signs in as
// the server's name, n makes the typed profile, and with no terminal nothing
// is made.
func TestClaudeAddInAnotherCaseOfAServerAccountAsksFirst(t *testing.T) {
	typed := strings.ToUpper(serverHeldName[:1]) + serverHeldName[1:]
	question := fmt.Sprintf("%q differs only in letter case from %q, a Claude account on server box2.\nDid you mean %q? [Y/n] ",
		typed, serverHeldName, serverHeldName)

	t.Run("Enter signs in as the server's name", func(t *testing.T) {
		m := noDefaultMachine(t, "home", "box2")
		plantDeadCopy(m.boxes["box2"], serverHeldName)
		out, err := m.runAnswering("\n", "claude", "addr", typed)
		if err != nil {
			t.Fatalf("add: %v\n%s", err, out)
		}
		if !strings.Contains(out, question) {
			t.Fatalf("the add did not ask\n%s\nbefore the login:\n%s", question, out)
		}
		requireMovedTo(t, m, out, serverHeldName, "box2")
		m.requireNoLocalProfile(typed)
	})

	t.Run("n creates the typed profile", func(t *testing.T) {
		m := noDefaultMachine(t, "home", "box2")
		plantDeadCopy(m.boxes["box2"], serverHeldName)
		out, err := m.runAnswering("n\n", "claude", "addr", typed)
		if err != nil {
			t.Fatalf("add: %v\n%s", err, out)
		}
		if !strings.Contains(out, question+fmt.Sprintf("Creating a new profile %q.\n", typed)) {
			t.Fatalf("the add did not ask, then say it creates the typed profile:\n%s", out)
		}
		m.requireRefreshToken(typed)
	})

	for _, args := range [][]string{
		{"claude", "addr", typed},
		{"claude", "add", typed},
		{"add", "claude", typed, "--oauth"},
	} {
		t.Run(strings.Join(args, " ")+", no terminal", func(t *testing.T) {
			m := noDefaultMachine(t, "home", "box2")
			plantDeadCopy(m.boxes["box2"], serverHeldName)
			before := m.claudeInvocations()
			out, err := m.run("sr", args...)
			want := fmt.Sprintf("%q differs only in letter case from %q, a Claude account on server box2; nothing was created. "+
				"If it is a new account, add --new.", typed, serverHeldName)
			if err == nil || err.Error() != want {
				t.Fatalf("got %v\nwant %s\n%s", err, want, out)
			}
			m.requireNoLogin(before, typed, out)
			if len(*m.verified) > 0 {
				t.Fatalf("a setup token was read and verified: %v", *m.verified)
			}
			if m.boxes["box2"].sawMethod(http.MethodPost, serverAccountImportPath) {
				t.Fatalf("something was sent to box2:\n%s", out)
			}
		})
	}

	t.Run("the exact name is the §109 move, unchanged", func(t *testing.T) {
		m := noDefaultMachine(t, "home", "box2")
		plantDeadCopy(m.boxes["box2"], serverHeldName)
		out, err := m.run("sr", "claude", "addr", serverHeldName)
		if err != nil {
			t.Fatalf("add: %v\n%s", err, out)
		}
		if strings.Contains(out, "Did you mean") {
			t.Fatalf("the exact name was asked about:\n%s", out)
		}
		requireMovedTo(t, m, out, serverHeldName, "box2")
	})
}

// --new on a name a configured server holds exactly is refused before any
// login (PATCHES §136). It went ahead, and §109 then moved the new login over
// the server's account: --new says the name is a new account, and that one is
// not. The refusal says which server holds it and that the same command
// without --new signs that account in again there.
func TestClaudeAddNewOnANameAServerHoldsIsRefused(t *testing.T) {
	want := fmt.Sprintf("--new: server box2 already has a Claude account named %q; nothing was created. "+
		"The same command without --new signs that account in again there.", serverHeldName)
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) *grammarMachine
		args  []string
	}{
		{"claude addr", func(t *testing.T) *grammarMachine { return noDefaultMachine(t, "home", "box2") },
			[]string{"claude", "addr", serverHeldName, "--new"}},
		{"claude add --oauth", func(t *testing.T) *grammarMachine { return noDefaultMachine(t, "home", "box2") },
			[]string{"claude", "add", "--new", serverHeldName, "--oauth"}},
		{"add claude --oauth, a server selected", func(t *testing.T) *grammarMachine { return newGrammarMachine(t, true, "home", "box2") },
			[]string{"add", "claude", serverHeldName, "--oauth", "--new"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := tc.setup(t)
			plantDeadCopy(m.boxes["box2"], serverHeldName)
			before := m.claudeInvocations()
			out, err := m.runAnswering("\n", tc.args...)
			if err == nil || err.Error() != want {
				t.Fatalf("got %v\nwant %s\n%s", err, want, out)
			}
			m.requireNoLogin(before, serverHeldName, out)
			for boxName, box := range m.boxes {
				if box.sawMethod(http.MethodPost, serverAccountImportPath) {
					t.Fatalf("something was sent to %s:\n%s", boxName, out)
				}
			}
		})
	}
}

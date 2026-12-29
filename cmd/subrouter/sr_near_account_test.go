package main

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// runAnswering is m.run for a person at a terminal who types answer.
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
		err = srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(answer), out: capture, errOut: capture,
			client: &http.Client{Timeout: 30 * time.Second}}.run(context.Background(), args)
	}()
	_ = capture.Close()
	body, readErr := os.ReadFile(capture.Name())
	if readErr != nil {
		m.t.Fatal(readErr)
	}
	return string(body), err
}

// asked is runAnswering, or a run without a terminal where nothing can be typed. An answer of "end" is a terminal that closes.
func (m *grammarMachine) asked(answer, line string) (string, error) {
	switch answer {
	case "":
		return m.run("sr", strings.Fields(line)...)
	case "end":
		answer = ""
	}
	return m.runAnswering(answer, strings.Fields(line)...)
}

// On 2026-12-19 the owner signed a Claude account in under a name one dropped letter from the name that a server had. A login goes to
// a server only under exactly its name there, so the typo made a second profile of one account, and two daemons served it. An add of a
// name one letter from another, or of the same letters in another case, asks first, and makes nothing where nobody can answer. --new
// says that the account is new, and is refused for a name that is there.
func TestAClaudeNameNearAnotherAsksFirst(t *testing.T) {
	const held, typo, upper = "alice@protocol.example", "alice@protcol.example", "Alice@protocol.example"
	const box2, none = "box2", ""
	for name, test := range map[string]struct {
		here, there  string // the account on this machine, and the one on box2
		line, answer string
		asks         bool
		new, at      string // the name that has a new login at the end, and the box that has it, "" for here
	}{
		"a box has it, Enter":                           {none, held, "claude addr " + typo, "\n", true, held, box2},
		"a box has it in another case, Enter":           {none, held, "claude addr " + upper, "\n", true, held, box2},
		"a box has it, and the add is for another box":  {none, held, "add claude " + typo + " --oauth", "\n", true, held, box2},
		"a box has it, n":                               {none, held, "claude addr " + typo, "n\n", true, typo, none},
		"a box has it, no terminal":                     {none, held, "claude addr " + typo, "", true, none, none},
		"a box has it, a setup token, no terminal":      {none, held, "claude add " + typo, "", true, none, none},
		"a box has it, another box, no terminal":        {none, held, "add claude " + typo + " --oauth", "", true, none, none},
		"this machine has it, y":                        {held, none, "claude addr " + typo, "y\n", true, held, none},
		"this machine has it, a word that is no answer": {held, none, "claude addr " + typo, "maybe\n", true, none, none},
		"this machine has it, the terminal closes":      {held, none, "claude addr " + typo, "end", true, none, none},
		"this machine has it, no terminal":              {held, none, "add claude " + typo, "", true, none, none},
		"the token takes the place of the answer":       {held, none, "claude add " + typo + " --token -", testSetupToken + "\n", true, none, none},
		"--new":                                    {held, none, "claude addr " + typo + " --new", "", false, typo, none},
		"--new, by the other words":                {held, none, "add claude " + typo + " --oauth --new", "", false, typo, none},
		"--new, and this machine has it":           {held, none, "claude addr " + held + " --new", "", false, none, none},
		"--new, and this machine has it otherwise": {held, none, "claude addr " + upper + " --new", "", false, none, none},
		"--new, and a box has it":                  {none, held, "claude addr " + held + " --new", "\n", false, none, none},
		"--new, and a box has it, for another box": {none, held, "add claude " + held + " --oauth --new", "\n", false, none, none},
		"numbered":                   {"seat3", none, "claude addr seat4", "", false, "seat4", none},
		"numbered, with more digits": {"box2", none, "claude addr box12", "", false, "box12", none},
		"two letters away":           {"seat", none, "claude addr seatss", "", false, "seatss", none},
		"another case of one here, which is that one":    {"Work", none, "claude addr work", "", false, "Work", none},
		"exactly the one of a box, though near one here": {"team-c", "team-a", "claude addr team-a", "", false, "team-a", box2},
	} {
		t.Run(name, func(t *testing.T) {
			m := noDefaultMachine(t, "home", box2)
			if strings.Contains(test.line, "--oauth") {
				t.Setenv("SUBROUTER_CODEX_SERVER", "home")
			}
			if test.here != none {
				m.addOAuthProfile(test.here)
				writeCredentialAsClaudeCode(t, test.here, "sk-ant-oat01-dead", "sk-ant-ort01-dead", time.Now().Add(-time.Hour))
			}
			if test.there != none {
				plantDeadCopy(m.boxes[box2], test.there)
			}
			before := m.claudeInvocations()
			out, err := m.asked(test.answer, test.line)
			said, where := out, "server box2"
			if err != nil {
				said += err.Error()
			}
			if test.there == none {
				where = "this machine"
			}
			if (err == nil) != (test.new != none) {
				t.Errorf("it ends with %v\n%s", err, out)
			}
			if asked := strings.Contains(said, `"`+test.here+test.there+`", a Claude account on `+where); asked != test.asks {
				t.Errorf("it says which account the name is near to: %t\n%s", asked, said)
			}
			if (test.answer == "" || strings.Contains(test.line, "--token")) && test.asks && !strings.Contains(said, "add --new") {
				t.Errorf("whoever cannot answer is not told how to say it:\n%s", said)
			}
			if runs := strings.TrimPrefix(m.claudeInvocations(), before); test.new == none && (strings.Contains(runs, "auth login") || strings.Contains(runs, "setup-token") || len(*m.verified) > 0) {
				t.Errorf("a login was begun, or a token taken:\n%s", runs)
			}
			var signedIn []string
			for _, profile := range agentclaude.DefaultStore().ListProfiles() {
				if credential, has := m.localCredential(profile.Name); has && credential.AccessToken != "sk-ant-oat01-dead" {
					signedIn = append(signedIn, profile.Name)
				}
			}
			if at := strings.Join(signedIn, " "); test.at == none && at != test.new || test.at != none && at != "" {
				t.Errorf("new logins here: %q", signedIn)
			}
			if test.at != none {
				requireMovedTo(t, m, out, test.new, test.at)
			} else if m.boxes["home"].importsSeen()+m.boxes[box2].importsSeen() > 0 {
				t.Errorf("a login was sent to a box:\n%s", out)
			}
		})
	}
}

// The same for the address that a Codex login has to have. Whoever cannot be asked keeps what was typed and is told: the login is
// checked against it afterwards.
func TestACodexAddressNearAnotherAsksFirst(t *testing.T) {
	const signsIn, near = "fresh@example.com", "a Codex account on "
	for name, test := range map[string]struct {
		box          bool // whether the account is on a box
		typed, says  string
		answer, asks string // asks is the address that it asks for
		begins       bool
	}{
		"y":                          {false, "frseh@example.com", "Signed in again as " + signsIn, "y\n", signsIn, true},
		"Enter":                      {false, "frseh@example.com", "Signed in again as " + signsIn, "\n", signsIn, true},
		"n":                          {false, "frseh@example.com", "expected frseh@example.com", "n\n", signsIn, true},
		"the terminal closes":        {false, "frseh@example.com", "nothing was added", "end", signsIn, false},
		"no terminal":                {false, "frseh@example.com", "expected frseh@example.com", "", signsIn, true},
		"in another case":            {false, "FRESH@example.com", "Signed in again as " + signsIn, "end", "", true},
		"two letters away":           {false, "frsh@exmple.com", "expected frsh@exmple.com", "end", "", true},
		"of a box, y":                {true, "svr@example.com", "expected srv@example.com", "y\n", "srv@example.com", true},
		"of a box, n":                {true, "svr@example.com", "expected svr@example.com", "n\n", "srv@example.com", true},
		"of a box, with no terminal": {true, "svr@example.com", "expected svr@example.com", "", "srv@example.com", true},
	} {
		t.Run(name, func(t *testing.T) {
			m := noDefaultMachine(t, "home")
			m.plantCodexAccount(signsIn)
			where := "this machine"
			if test.box {
				where = "server home"
				m.boxes["home"].plantCodex(t, "codex-owner-0123", "srv@example.com")
				t.Setenv("SUBROUTER_CODEX_SERVER", "home")
			}
			out, err := m.asked(test.answer, "codex add "+test.typed)
			if err != nil {
				out += err.Error()
			}
			if (err == nil) != strings.HasPrefix(test.says, "Signed in") || !strings.Contains(out, test.says) || strings.Contains(out, "codex-owner-") {
				t.Errorf("it ends with %v:\n%s", err, out)
			}
			if asks := strings.Contains(out, `"`+test.asks+`", `+near+where); asks != (test.asks != "") {
				t.Errorf("it names the account that this is near to: %t\n%s", asks, out)
			}
			if begun := len(m.codexInvocations()) > 0; begun != test.begins {
				t.Errorf("a login was begun: %t\n%s", begun, out)
			}
			if test.box && m.boxes["home"].importsSeen() > 0 {
				t.Errorf("the login of somebody else was sent:\n%s", out)
			}
		})
	}
}

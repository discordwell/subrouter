package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/config"
)

// tokenVerb runs subrouter token. It goes by the real clock, as serve's own look at a token does.
func tokenVerb(line string) (out, errOut string, err error) {
	var stdout, stderr bytes.Buffer
	err = tokenCommand(strings.Fields(line), &stdout, &stderr, time.Now)
	return stdout.String(), stderr.String(), err
}

// servedSessions is a --sessions with which serve has run: its store leaves <sessions>.lock.
func servedSessions(t *testing.T) string {
	t.Helper()
	sessions := filepath.Join(t.TempDir(), "state", "sessions.json")
	putFile(t, sessions+".lock", "")
	return sessions
}

// A token that is minted here is good where serve looks, in the folder of its --sessions or of SUBROUTER_SESSIONS, with its role and
// until its end, and no longer once it is revoked. Its secret is all that stdout has, for `$(subrouter token mint …)`, and is shown once.
func TestATokenIsGoodWhereServeLooks(t *testing.T) {
	sessions := servedSessions(t)
	folder := filepath.Dir(sessions)
	serve := serveAccessTokens(folder, nil)
	const day = 24 * time.Hour
	date := time.Now().UTC().Add(40 * day).Truncate(day)
	for _, test := range []struct {
		name, role, expires string
		lives               time.Duration
		renew               bool
	}{
		{"alice", "membership", "", 90 * day, false}, {"laptop", "peer", "30d", 30 * day, false}, {"soon", "admin", "36h", 36 * time.Hour, true},
		{"bob", "admin", date.Format("2006-01-02"), time.Until(date), false}, {"carol", "admin", date.Format(time.RFC3339), time.Until(date), false},
	} {
		line := "mint " + test.name + " --role " + test.role
		if test.expires != "" {
			line += " --expires " + test.expires
		}
		if test.name == "alice" {
			line += " --sessions " + sessions
		}
		stdout, stderr, err := tokenVerb(line)
		t.Setenv("SUBROUTER_SESSIONS", sessions) // from here on as the installed unit has it
		secret := strings.TrimSpace(stdout)
		if err != nil || stdout != secret+"\n" || !strings.HasPrefix(secret, accesstoken.Prefix) || strings.ContainsAny(secret, " \n") || strings.Contains(stderr, secret) {
			t.Fatalf("token %s: %v, with %d bytes on stdout, and on stderr\n%s", line, err, len(stdout), stderr)
		}
		got := serve.Check(secret)
		if late := time.Until(got.Token.ExpiresAt) - test.lives; got.Verdict != accesstoken.VerdictValid || got.Token.Name != test.name || string(got.Token.Role) != test.role || late.Abs() > time.Minute {
			t.Errorf("token %s: serve reads %+v", line, got)
		}
		listed, _, err := tokenVerb("list")
		if err != nil || strings.Contains(listed, secret) || strings.Contains(listed, accesstoken.HashSecret(secret)) || !strings.Contains(listed, folder) {
			t.Errorf("the list fails (%v), shows a secret or does not say where it looks:\n%s", err, listed)
		}
		for row := range strings.Lines(listed) {
			if strings.HasPrefix(row, test.name+" ") && (strings.Contains(row, "RENEW") != test.renew || !strings.Contains(row, "active") || !strings.Contains(row, test.role)) {
				t.Errorf("it lists %q", row)
			}
		}
		if said, _, err := tokenVerb("revoke " + test.name); err != nil || !strings.Contains(said, folder) || serve.Check(secret).Verdict != accesstoken.VerdictRevoked {
			t.Errorf("revoked, serve still takes it, or nobody is told where: %v, %s", err, said)
		}
		if listed, _, _ := tokenVerb("list"); !strings.Contains(listed, "revoked") {
			t.Errorf("the list after it:\n%s", listed)
		}
	}
}

// A verb that is refused makes nothing. Above all in a folder where serve has never run, as the one of whoever forgets --sessions on a
// box: a token there is none, a list says "no tokens" while live ones exist, and a revoked one still works.
func TestATokenVerbThatIsRefusedDoesNothing(t *testing.T) {
	sessions, stranger := servedSessions(t), filepath.Join(t.TempDir(), "home", ".subrouter", "sessions.json")
	for line, says := range map[string]string{
		"mint alice --sessions " + sessions:                                   "peer", // the roles to choose from
		"mint alice --role proxy --sessions " + sessions:                      "",
		"mint --role admin --sessions " + sessions:                            "",
		"mint alice --role admin --expires 2020-01-01 --sessions " + sessions: "",
		"mint alice --role admin --expires soon --sessions " + sessions:       "",
		"mint alice --role admin --expires 0d --sessions " + sessions:         "",
		"mint alice --role admin --expires -1h --sessions " + sessions:        "",
		"mint alice --role membership --sessions " + stranger:                 "SUBROUTER_SESSIONS",
		"list --sessions " + stranger:                                         "SUBROUTER_SESSIONS",
		"revoke alice --sessions " + stranger:                                 "SUBROUTER_SESSIONS",
	} {
		if stdout, _, err := tokenVerb(line); err == nil || !strings.Contains(err.Error(), says) || stdout != "" {
			t.Errorf("token %s: %v, with %q on stdout", line, err, stdout)
		}
	}
	if _, err := os.Stat(accesstoken.PathIn(filepath.Dir(sessions))); err == nil {
		t.Error("there is a file of tokens")
	}
	if _, err := os.Stat(filepath.Dir(stranger)); err == nil {
		t.Error("the other folder was made")
	}
}

// A machine gets its tokens before its daemon starts for the first time: that one does not start at an address that others reach
// while none is good. config.json says that the state folder is a daemon's, and without --sessions it is the folder that is meant.
func TestTokensCanBeMintedBeforeTheFirstStart(t *testing.T) {
	stateDir := settingsHome(t)
	mint := func() error {
		return tokenCommand([]string{"mint", "me", "--role", "admin"}, io.Discard, io.Discard, time.Now)
	}
	if err := mint(); err == nil || accesstoken.NewChecker(accesstoken.PathIn(stateDir), nil).HasAdmin() {
		t.Fatalf("a folder that is no daemon's takes a token: %v", err)
	}
	putFile(t, config.PathIn(stateDir), `{}`)
	if err := mint(); err != nil || !accesstoken.NewChecker(accesstoken.PathIn(stateDir), nil).HasAdmin() {
		t.Fatalf("with a config.json: %v", err)
	}
}

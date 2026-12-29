package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
)

// `sr pick --help` picked, `sr import --help` imported, and `sr daemon stop
// --help` stopped the daemon.
func TestHelpNeverRunsTheCommand(t *testing.T) {
	store := newCodexSwitchMachine(t)
	home := os.Getenv("HOME")
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	saveCodexRecord(t, store, "pool@example.com", accounts.CodexOAuthOriginIsolatedServerLogin, testCodexAuth("pool@example.com", "acct_pool"))
	if err := accounts.WriteActiveCodexAuth(testCodexAuth("own@example.com", "acct_own")); err != nil {
		t.Fatal(err)
	}
	files := func() map[string]string {
		out := map[string]string{}
		err := filepath.WalkDir(home, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || strings.HasSuffix(path, ".lock") {
				return err
			}
			body, err := os.ReadFile(path)
			out[path] = string(body)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	lines := [][]string{
		{"pick", "claude"}, {"import", "codex"}, {"switch", "pool@example.com"}, {"g", "pool@example.com"}, {"remove", "pool@example.com"},
		{"codex", "add", "new@example.com"}, {"codex", "remove", "pool@example.com"}, {"codex", "attest-legacy"}, {"codex", "reset", "pool@example.com"},
		{"add", "claude", "work"}, {"claude", "add", "work"}, {"claude", "addr", "work"}, {"claude", "remove", "work"}, {"claude", "run"}, {"claude", "proxy"},
		{"daemon", "stop"}, {"daemon", "restart"}, {"box", "remove", "home"}, {"box", "add", "home"}, {"storage", "local"}, {"agent", "codex"},
		{"reset", "pool@example.com"}, {"status", "--json"},
	}
	for _, c := range rows() {
		if c.gone == "" && !c.is(hidden|ownFlags) && c.words != "codex" {
			lines = append(lines, strings.Fields(c.words))
		}
	}
	before := files()
	for _, line := range lines {
		for _, help := range []string{"--help", "-h"} {
			var out bytes.Buffer
			runner := srRunner{program: "sr", store: store, in: strings.NewReader(""), out: &out, errOut: &out,
				client: &http.Client{Transport: srRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					t.Errorf("sr %s %s asks %s", strings.Join(line, " "), help, r.URL)
					return nil, errors.New("no network")
				})}}
			err := runner.run(context.Background(), append(slices.Clone(line), help))
			if err != nil || out.Len() == 0 {
				t.Errorf("sr %s %s: %v\n%s", strings.Join(line, " "), help, err, out.String())
			}
			if after := files(); !reflect.DeepEqual(after, before) {
				t.Fatalf("sr %s %s changed a file", strings.Join(line, " "), help)
			}
		}
	}
}

// The page of one command has its options and those of no other. `sr setup --help` printed 160 lines about everything, and none of the
// options of setup.
func TestThePageOfACommandHasItsOwnOptions(t *testing.T) {
	ownHome(t)
	for _, line := range []string{"setup --help", "help setup", "setup -h"} {
		var out bytes.Buffer
		err := (srRunner{program: "sr", out: &out, errOut: &out}).run(t.Context(), strings.Fields(line))
		if said := out.String(); err != nil || !strings.Contains(said, "--plan") || !strings.Contains(said, "--no-background") || strings.Contains(said, "--weeks") || strings.Contains(said, "sr status") {
			t.Errorf("sr %s: %v\n%s", line, err, said)
		}
	}
}

// What an agent's own command line says is not read as ours.
func TestHelpForTheAgentIsPassedOn(t *testing.T) {
	for _, line := range []string{"codex --help", "codex exec --help", "claude work --help", "claude run work --help", "claude run -- --help", "naked claude --help", "claude proxy help me"} {
		if c, args := find("sr", strings.Fields(line)); asksForHelp(c, args) {
			t.Errorf("sr %s is explained", line)
		}
	}
}

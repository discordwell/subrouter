package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io/fs"
	"maps"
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
	for _, word := range slices.Sorted(maps.Keys(directSRCommands)) {
		if word != "addr" && word != "key-credit" && word != "key-credits" { // refused with a line of their own
			lines = append(lines, []string{word})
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
			if err != nil && !errors.Is(err, flag.ErrHelp) || out.Len() == 0 {
				t.Errorf("sr %s %s: %v\n%s", strings.Join(line, " "), help, err, out.String())
			}
			if after := files(); !reflect.DeepEqual(after, before) {
				t.Fatalf("sr %s %s changed a file", strings.Join(line, " "), help)
			}
		}
	}
}

// What an agent's own command line says is not read as ours.
func TestHelpForTheAgentIsPassedOn(t *testing.T) {
	for _, line := range []string{"codex --help", "codex exec --help", "claude work --help", "claude run work --help", "claude run -- --help", "naked claude --help"} {
		args := strings.Fields(line)
		if got := onlyExplain(args); !slices.Equal(got, args) {
			t.Errorf("sr %s became sr %s", line, strings.Join(got, " "))
		}
	}
}

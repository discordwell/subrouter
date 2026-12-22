package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/agents/claude"
)

// A list of profiles that cannot be read is no empty one. With its last copy
// everybody goes on working, and only what would write the list waits; a
// sign-in says so before the browser. Without the copy the commands name the
// files, where they said that there is no profile.
func TestTheCommandsOnADamagedProfileList(t *testing.T) {
	store := claude.Store{Dir: filepath.Join(sandboxHostConfig(t), "state/codex")}
	for _, name := range []string{"harbor", "meadow"} {
		if err := store.ImportProfileCredential(name, claude.CredentialInfo{AccessToken: "a", RefreshToken: "b", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	run := func(args ...string) error {
		out.Reset()
		return claudeRunner{store: store, in: strings.NewReader(""), out: &out, errOut: &out}.run(context.Background(), args)
	}
	named := func(err error) bool { return err != nil && strings.Contains(err.Error(), store.ProfilesPath()) }

	if err := os.WriteFile(store.ProfilesPath(), []byte(`{"profiles": {"har`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"addr", "harbor"}, {"add", "copper", "--token", "-"}, {"login"}, {"switch", "meadow"}} {
		if err := run(args...); !named(err) || !strings.Contains(err.Error(), "nothing was changed") || out.Len() > 0 {
			t.Errorf("sr claude %v ends with %v and says %q", args, err, out.String())
		}
	}
	if dir, _, err := proxyClaudeInvocation(store, []string{"run", "meadow"}); err != nil || dir != store.ClaudeConfigDir("meadow") {
		t.Errorf("a launch on meadow gets %q, %v", dir, err)
	}
	if err := run("env", "meadow"); err != nil || !strings.Contains(out.String(), store.ClaudeConfigDir("meadow")) {
		t.Errorf("sr claude env meadow: %v, %q", err, out.String())
	}

	if err := os.Remove(store.ProfilesPath() + ".last"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{nil, {"list"}, {"env", "meadow"}, {"remove", "meadow"}, {"run", "meadow"}, {"addr", "harbor"}} {
		if err := run(args...); !named(err) || out.Len() > 0 {
			t.Errorf("sr claude %v ends with %v and says %q", args, err, out.String())
		}
	}
	if err := run("addr", "harbor"); !strings.Contains(err.Error(), "sign in to each account again") {
		t.Errorf("who has lost both files is not told what is left to do: %v", err)
	}
	if _, _, err := proxyClaudeInvocation(store, []string{"run", "meadow"}); !named(err) {
		t.Errorf("a launch on meadow ends with %v", err)
	}
	if err := run("--help"); err != nil {
		t.Errorf("no help: %v", err)
	}
}

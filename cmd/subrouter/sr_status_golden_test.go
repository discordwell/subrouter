package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
)

const srStatusUsageFixture = "testdata/sr_status_usage_status.json"

// requireGolden holds what a command prints against a file of testdata. UPDATE_GOLDEN=1 writes that anew.
func requireGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil || got != string(want) {
		t.Errorf("%s: %v\n--- want\n%s\n--- got\n%s", name, err, want, got)
	}
}

// runSRStatusAgainstFixture runs `sr <args>` on a machine without an account,
// whose daemon has the recorded page of one box. The page is in the box's
// section, "Server: team".
func runSRStatusAgainstFixture(t *testing.T, args []string, fixturePaths ...string) (string, error) {
	t.Helper()
	columns := os.Getenv("COLUMNS")
	runner, out := statusMachine(t)
	if columns != "" {
		t.Setenv("COLUMNS", columns)
	}
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	(&daemonPages{own: plotJSON("[]"), boxes: plotPeersBody(t, recordedBox(t, append(fixturePaths, srStatusUsageFixture)[0]))}).serve(t)
	err := runner.run(t.Context(), args)
	return out.String(), err
}

// recordedBox is a box whose page of its accounts was recorded in a file.
func recordedBox(t *testing.T, path string) proxy.PeerUsageView {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return proxy.PeerUsageView{Name: "team", URL: "https://203.0.113.7:31416", Reachable: true, AsOf: time.Now().UTC().Format(time.RFC3339), Accounts: body}
}

// The whole page of a person, with a box, an account that nobody can read, and an API key.
func TestSRStatusTextMatchesGolden(t *testing.T) {
	got, err := runSRStatusAgainstFixture(t, []string{"status"})
	if err != nil {
		t.Fatal(err)
	}
	requireGolden(t, "sr_status_text.golden", got)
}

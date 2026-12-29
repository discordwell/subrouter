package main

import (
	"flag"
	"os"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
)

var updateStatusGolden = flag.Bool("update-status-golden", false, "rewrite testdata/sr_status_text.golden from the current renderer")

const (
	srStatusUsageFixture = "testdata/sr_status_usage_status.json"
	srStatusTextGolden   = "testdata/sr_status_text.golden"
)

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

// TestSRStatusTextMatchesGolden pins the human `sr status` table byte for
// byte, so machine-readable output can be added without moving a column. The
// golden is this fork's view (upstream merge 2026-11): the local section, then
// the box's (unnumbered, as printBoxes renders it), the
// Claude and Codex tables of PATCHES §113 (the plan in the title, Week, 5h,
// Rolls, Resets and one Status cell), and the §36 repair hint.
func TestSRStatusTextMatchesGolden(t *testing.T) {
	got, err := runSRStatusAgainstFixture(t, []string{"status"})
	if err != nil {
		t.Fatal(err)
	}
	if *updateStatusGolden {
		if err := os.WriteFile(srStatusTextGolden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(srStatusTextGolden)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("sr status text changed.\n--- want\n%s\n--- got\n%s", want, got)
	}
}

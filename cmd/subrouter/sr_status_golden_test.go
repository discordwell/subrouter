package main

import (
	"flag"
	"os"
	"strings"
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

// Exercise the status command through a recorded page, including
// tier/credit metadata and revoked credentials that previously crowded out quota.
func TestSRStatusQuotaTableFitsTerminal(t *testing.T) {
	for _, width := range []string{"200", "0"} {
		t.Run(width, func(t *testing.T) {
			t.Setenv("COLUMNS", width)
			assertSRStatusQuotaTable(t)
		})
	}
}

func assertSRStatusQuotaTable(t *testing.T) {
	t.Helper()
	got, err := runSRStatusAgainstFixture(t, []string{"status"}, "testdata/sr_status_layout.json")
	if err != nil {
		t.Fatal(err)
	}
	claudeStart := strings.Index(got, "Claude · ")
	if claudeStart < 0 {
		t.Fatalf("missing Claude table:\n%s", got)
	}
	for _, section := range []string{got[:claudeStart], got[claudeStart:]} {
		var header string
		for _, line := range strings.Split(section, "\n") {
			if strings.Contains(line, "Account") && strings.Contains(line, "Week") {
				header = line
				break
			}
		}
		// PATCHES §113: the week and its roll, and the 5h when it was read.
		if !strings.Contains(header, "5h") || !strings.Contains(header, "Week") || !strings.Contains(header, "Rolls") {
			t.Fatalf("missing explicit quota columns: %q", header)
		}
	}
	claude := got[claudeStart:]
	for _, unwanted := range []string{"Plan", "unknown", "ac...", "co...", "re..."} {
		if strings.Contains(claude, unwanted) {
			t.Fatalf("Claude table contains %q:\n%s", unwanted, got)
		}
	}
	if !strings.Contains(claude, "Status") || !strings.Contains(claude, "week out") {
		t.Fatalf("Claude status must remain visible without a terminal:\n%s", claude)
	}
	for _, want := range []string{
		"primary.subscription.account@example.test", "primary.codex.account@example.test",
		"week out", "revoked", "5d13h", "spend order: ", "$12.50/$50.00",
		"$187.20/$200 exp 10-24", "revoked since 10-09 01:00Z",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q:\n%s", want, got)
		}
	}
	for _, line := range strings.Split(claude, "\n") {
		if strings.Contains(line, "Account") && !strings.HasSuffix(strings.TrimSpace(line), "Detail") {
			t.Fatalf("Detail must be the last column: %q", line)
		}
	}
	if os.Getenv("COLUMNS") == "200" {
		assertUsageGridLineWidths(t, got, 200)
	}
	t.Logf("status (COLUMNS=%s):\n%s", os.Getenv("COLUMNS"), got)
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

//go:build !windows

package deploytests

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// The setup tools' cases (setup-tools-test.sh): subrouter-unbrick
// and subrouter-quickstart. Removing one from the harness
// fails this test, so a behaviour cannot lose its test silently.
var requiredSetupToolCases = []string{
	// The harness fails a case whose stubs were handed the live job's label or
	// port (PATCHES §76).
	"harness-fails-a-stub-handed-the-live-job",
	// subrouter-unbrick: takes Claude Code and Codex off the daemon, where the
	// Go writers put them, and can be undone.
	"unbrick-removes-only-the-anthropic-keys",
	"unbrick-disables-every-codex-routing-key",
	"unbrick-follows-claude-config-dir-and-codex-home",
	"unbrick-reports-shell-exports-and-edits-none",
	"unbrick-leaves-a-settings-json-it-cannot-read",
	"unbrick-check-touches-nothing",
	"unbrick-restore-puts-back-the-newest-backup",
	// subrouter-quickstart: it runs on macOS only; setup is confirmed; a running daemon is upgraded only by deploy-laptop.sh; no
	// client goes to an empty pool or to a daemon that has not logged a turn;
	// the cutover is proved, and put back exactly when its proof fails.
	"quickstart-refuses-off-macos",
	"quickstart-peer-needs-a-token-file",
	"quickstart-peer-https-needs-a-fingerprint",
	"quickstart-peer-check-says-the-command",
	"quickstart-a-box-is-a-pool",
	"quickstart-peer-step-adds-the-box",
	"quickstart-preflight-refuses-shell-exports",
	"quickstart-preflight-refuses-a-broken-settings-json",
	"quickstart-go-version-read-in-the-module",
	"quickstart-go-local-toolchain-below-go-mod",
	"quickstart-go-failed-fetch-stops",
	"quickstart-go-stalled-fetch-is-bounded",
	"quickstart-install-confirms-setup",
	"quickstart-upgrade-names-the-stale-daemon",
	"quickstart-upgrade-reads-the-supervised-worker",
	"quickstart-upgrade-same-build-is-quiet",
	"quickstart-upgrade-same-commit-is-quiet",
	"quickstart-accounts-empty-pool-needs-a-human",
	"quickstart-prove-shows-the-token-of-config-json",
	"quickstart-prove-needs-a-fresh-log-line",
	"quickstart-prove-names-a-quiet-log-level",
	"quickstart-prove-reads-the-rotated-log",
	"quickstart-prove-accepts-a-peer-turn",
	"quickstart-prove-needs-the-marker",
	"quickstart-prove-goes-through-the-daemon-with-its-token",
	"quickstart-reproof-reads-only-settings-json",
	"quickstart-cutover-writes-the-daemon-and-its-token",
	"quickstart-local-base-url-in-the-go-form",
	"quickstart-cutover-keeps-the-token-private",
	"quickstart-cutover-respects-a-chosen-cache-ttl",
	"quickstart-cutover-follows-claude-config-dir",
	"quickstart-cutover-revert-removes-a-file-it-created",
	"quickstart-cutover-revert-ignores-older-backups",
	"quickstart-cutover-revert-restores-the-file-byte-for-byte",
	"quickstart-cutover-linked-settings-json",
	"quickstart-cutover-revert-on-a-timed-out-reproof",
	"quickstart-rollback-after-fresh-mac-cutover",
	"quickstart-rollback-leaves-codex-alone",
	"quickstart-rollback-skips-backups-on-the-daemon",
	"quickstart-rollback-puts-a-link-back",
	"quickstart-rerun-over-a-routed-link",
	"quickstart-rollback-without-a-backup-off-the-daemon",
	"quickstart-rerun-keeps-the-pre-install-backup",
	"quickstart-rerun-names-a-cut-over-backup",
	"quickstart-done-says-where-sr-is",
	"quickstart-done-sr-on-path",
}

// On macOS the harness runs each tool inside sandbox-exec, which refuses exec
// of launchctl. Without it only the stubs keep a tool off this Mac's launchd,
// and a stopped deploy test once outlived its stubs and unloaded the live
// service (PATCHES §76). So, as for the deploy cases, a Mac runs these cases
// only sandboxed.
func setupToolsFenceRefusal(goos string, getenv func(string) string, lookPath func(string) (string, error)) string {
	if goos != "darwin" {
		return ""
	}
	var why string
	if v := getenv("SETUP_TOOLS_SANDBOX"); v != "" && v != "1" {
		why = "SETUP_TOOLS_SANDBOX=" + v + " turns off the harness's sandbox"
	} else if _, err := lookPath("sandbox-exec"); err != nil {
		why = "there is no sandbox-exec on PATH for the harness's sandbox"
	} else {
		return ""
	}
	return "refusing to run the setup tool cases on macOS outside a sandbox: " + why +
		", which refuses exec of launchctl (ops/PATCHES.md §76). Leave SETUP_TOOLS_SANDBOX unset, or run them on Linux."
}

func TestSetupToolsRefuseAMacOutsideTheirSandbox(t *testing.T) {
	sandbox := func(value string) func(string) string {
		return func(key string) string {
			if key == "SETUP_TOOLS_SANDBOX" {
				return value
			}
			return ""
		}
	}
	found := func(string) (string, error) { return "/usr/bin/sandbox-exec", nil }
	missing := func(string) (string, error) { return "", exec.ErrNotFound }
	for _, c := range []struct {
		run     string
		goos    string
		value   string
		look    func(string) (string, error)
		refused bool
	}{
		{"a Mac, by default", "darwin", "", found, false},
		{"a Mac, SETUP_TOOLS_SANDBOX=1", "darwin", "1", found, false},
		{"a Mac, SETUP_TOOLS_SANDBOX=0", "darwin", "0", found, true},
		{"a Mac without sandbox-exec", "darwin", "", missing, true},
		{"Linux, SETUP_TOOLS_SANDBOX=0", "linux", "0", missing, false},
	} {
		why := setupToolsFenceRefusal(c.goos, sandbox(c.value), c.look)
		if c.refused && why == "" {
			t.Errorf("%s would run the cases", c.run)
		}
		if !c.refused && why != "" {
			t.Errorf("%s was refused: %s", c.run, why)
		}
	}
}

// TestSetupTools runs each case of setup-tools-test.sh as its own subtest, on
// macOS only inside the harness's sandbox (setupToolsFenceRefusal):
//
//	cd ops && go test -count=1 -run TestSetupTools ./deploy/tests
//	cd ops && go test -count=1 -run 'TestSetupTools/quickstart-a-box-is-a-pool$' ./deploy/tests
func TestSetupTools(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: whole installs on stand-ins")
	}
	if why := setupToolsFenceRefusal(runtime.GOOS, os.Getenv, exec.LookPath); why != "" {
		t.Fatal(why)
	}
	for _, tool := range []string{"bash", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s is required to run the setup tool harness: %v", tool, err)
		}
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	harness := filepath.Join(wd, "setup-tools-test.sh")
	src, err := os.ReadFile(harness)
	if err != nil {
		t.Fatalf("read harness: %v", err)
	}
	seen := map[string]bool{}
	var cases []string
	for _, m := range caseLine.FindAllStringSubmatch(string(src), -1) {
		if seen[m[1]] {
			t.Fatalf("case %q is defined twice in %s", m[1], harness)
		}
		seen[m[1]] = true
		cases = append(cases, m[1])
	}
	for _, name := range requiredSetupToolCases {
		if !seen[name] {
			t.Errorf("harness lost the case %q", name)
		}
	}
	if t.Failed() {
		t.FailNow()
	}

	assertions := regexp.MustCompile(`setup tool tests: [1-9][0-9]* assertions passed, 0 failed`)
	slots := make(chan struct{}, 6)
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			slots <- struct{}{}
			defer func() { <-slots }()
			cmd := exec.Command("bash", harness, "="+name)
			cmd.Dir = wd
			cmd.Env = append(os.Environ(), "SETUP_TOOLS_JOBS=1", "KEEP=")
			out, err := cmd.CombinedOutput()
			text := string(out)
			if err != nil {
				t.Fatalf("case %s failed: %v\n%s", name, err, text)
			}
			// A zero exit is not enough: require the case's own verdict line
			// and a non-zero assertion count.
			if !strings.Contains(text, "\n  ok   "+name+"\n") {
				t.Fatalf("case %s exited 0 without its ok verdict:\n%s", name, text)
			}
			if !assertions.MatchString(text) {
				t.Fatalf("case %s ran no assertions:\n%s", name, text)
			}
		})
	}
}

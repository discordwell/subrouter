package deploytests

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The owner, 2026-09-29: the tests that need a Mac run on a Mac that serves the pool, and must be safe there. Once a stopped test
// run unloaded the live service (2026-11-21), so ops/bin/sr-local-ci starts no test before the sandbox was seen to refuse. Linux
// stands in for the Mac: uname says Darwin, and a made-up sandbox-exec refuses what the real one does, but for what a case lets by.
func TestLocalCIStartsNothingWithoutItsFence(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("stands in for a Mac on Linux")
	}
	script, err := filepath.Abs("../../bin/sr-local-ci")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		sandbox string // what the sandbox lets by, "none" for no sandbox at all
		args    []string
		exit    int
		says    string
	}{
		{"no sandbox", "none", nil, 2, "there is no sandbox-exec"},
		{"launchctl runs", "launchctl", nil, 2, "lets a test run launchctl"},
		{"the Keychain's tool runs", "security", nil, 2, "lets a test run the Keychain's own tool"},
		{"the daemon answers", "Socket", nil, 2, "lets a test reach the live daemon"},
		{"the home can be written", "mkdir", nil, 2, "lets a test write into"},
		{"all is refused", "", nil, 7, "./internal/agents/claude"},
		{"one package", "", []string{"./internal/relay", "-run", "TestX"}, 7, "./internal/relay -run TestX"},
	} {
		t.Run(test.name, func(t *testing.T) {
			bin, home := t.TempDir(), t.TempDir()
			ran := filepath.Join(bin, "ran")
			write := func(name, body string) {
				path := filepath.Join(bin, name)
				if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755)); err != nil {
					t.Fatal(err)
				}
			}
			write("uname", "echo Darwin")
			golang := `case "$1 $2" in
"env GOROOT") echo ` + bin + `/root ;;
env*) echo ` + home + `/go-$2 ;;
test*) { echo "$@"; command -v security; env; } > ` + ran + `; exit 7 ;;
esac`
			write("go", golang)
			write("root/bin/go", golang)
			if test.sandbox != "none" {
				write("sandbox-exec", `shift 2
for refused in launchctl security Socket mkdir; do
  case "$*" in *"command -v"*) ;; *"$refused"*) [ "$refused" != "`+test.sandbox+`" ] || exit 0; echo "Operation not permitted" >&2; exit 71 ;; esac
done
exec "$@"`)
			}
			command := exec.Command("bash", append([]string{script}, test.args...)...)
			command.Env = append(os.Environ(), "PATH="+bin+":/usr/bin:/bin", "HOME="+home, "ANTHROPIC_AUTH_TOKEN=live", "SUBROUTER_STATE_DIR="+home)
			output, _ := command.CombinedOutput()
			started, _ := os.ReadFile(ran)
			said := string(output) + string(started)
			if code := command.ProcessState.ExitCode(); code != test.exit || !strings.Contains(said, test.says) {
				t.Errorf("exit %d, want %d and %q in\n%s", code, test.exit, test.says, said)
			}
			if fenced := test.sandbox == ""; fenced != (len(started) > 0) {
				t.Fatalf("a test was started: %v\n%s", !fenced, said)
			} else if !fenced {
				return
			}
			for _, leak := range []string{"ANTHROPIC_AUTH_TOKEN", "SUBROUTER_STATE_DIR", "HOME=" + home + "\n", "/usr/bin/security\n"} {
				if strings.Contains(string(started), leak) {
					t.Errorf("%q reached the test:\n%s", leak, started)
				}
			}
			if !strings.Contains(string(started), "/bin/security\n") || !strings.Contains(string(started), "SR_LOCAL_CI_SANDBOX=1") {
				t.Errorf("the test has no stand-in for security, or is not told of the fence:\n%s", started)
			}
		})
	}
}

//go:build !windows

// Package deploytests runs the shell tests of the scripts in ops/bin and
// ops/deploy, one Go subtest per case:
//
//	deploy/docker/test.sh ops ./deploy/tests
//	cd ops && go test -count=1 -run 'TestDeployScripts/laptop-ok$' ./deploy/tests
//
// The harnesses stub every command that could touch a real machine (sudo,
// systemctl, launchctl, curl, codesign, ...), and move every fixed path under
// the case's directory. On a Mac they run only sandboxed (see requireFence).
package deploytests

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

var (
	caseLine = regexp.MustCompile(`(?m)^if begin ([A-Za-z0-9_-]+); then$`)
	verdict  = regexp.MustCompile(` tests: [1-9][0-9]* assertions passed, 0 failed`)
)

// runCases runs each case of a shell test file as a subtest of its own. Six at
// a time: they wait for programs to start, and more only make each one slower.
func runCases(t *testing.T, file string, env ...string) {
	t.Helper()
	if testing.Short() {
		t.Skip("not with -short: whole deploys and installs on stand-ins")
	}
	src, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	cases := caseLine.FindAllStringSubmatch(string(src), -1)
	if len(cases) == 0 {
		t.Fatalf("found no case in %s; the pattern no longer matches", file)
	}
	seen := map[string]bool{}
	slots := make(chan struct{}, 6)
	for _, match := range cases {
		name := match[1]
		if seen[name] {
			t.Fatalf("case %q is defined twice in %s", name, file)
		}
		seen[name] = true
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			slots <- struct{}{}
			defer func() { <-slots }()
			cmd := exec.Command("bash", file, "="+name)
			cmd.Env = append(append(os.Environ(), "KEEP="), env...)
			out, err := cmd.CombinedOutput()
			// An exit of 0 is not enough: the case has to say that it is done, after one check at least.
			if text := string(out); err != nil || !strings.Contains(text, "\n  ok   "+name+"\n") || !verdict.MatchString(text) {
				t.Fatalf("case %s: %v\n%s", name, err, text)
			}
		})
	}
}

func TestDeployScripts(t *testing.T) {
	requireFence(t)
	runCases(t, "deploy-scripts-test.sh", "DEPLOY_TESTS_JOBS=1")
}

func TestWatchdog(t *testing.T) {
	requireFence(t)
	runCases(t, "watchdog-test.sh")
}

func TestStandbyInstall(t *testing.T) {
	requireFence(t)
	runCases(t, "standby-install-test.sh")
}

// Its harness has a sandbox of its own on a Mac.
func TestSetupTools(t *testing.T) {
	runCases(t, "setup-tools-test.sh", "SETUP_TOOLS_JOBS=1")
}

// On a Mac the real launchctl is one PATH entry behind the harness's stubs. A
// stopped plain `go test ./...` here once left a detached deploy-laptop.sh
// running after its stubs were deleted, and it unloaded the developer's live
// service (PATCHES §76). The test label now keeps such a run off the live job,
// and on macOS the cases still run only under a sandbox that refuses exec of
// launchctl: the harness's own (DEPLOY_TESTS_SANDBOX=1), or sr-local-ci's,
// which says so with SR_LOCAL_CI_SANDBOX=1 (a sandbox-exec inside it would be
// refused). Linux has no launchctl, so CI and Docker runs are unchanged. The
// variables only say which sandbox; the harness itself checks that it refuses
// launchctl before any case runs.
func requireFence(t *testing.T) {
	t.Helper()
	if why := fenceRefusal(runtime.GOOS, os.Getenv); why != "" {
		t.Fatal(why)
	}
}

// The ways to run the cases that the refusal names.
var safeDeployTestCommands = []struct{ command, where string }{
	{"deploy/docker/test.sh ops ./deploy/tests", "Linux, in Docker"},
	{"ops/bin/sr-local-ci deploy", "this Mac, sandboxed"},
	{"cd ops && DEPLOY_TESTS_SANDBOX=1 go test -count=1 ./deploy/tests", "this Mac, each script sandboxed"},
}

func fenceRefusal(goos string, getenv func(string) string) string {
	if goos != "darwin" || getenv("DEPLOY_TESTS_SANDBOX") == "1" || getenv("SR_LOCAL_CI_SANDBOX") == "1" {
		return ""
	}
	why := `refusing to run the deploy script cases on macOS outside a sandbox: they drive scripts that call launchctl, and a stopped plain "go test" once unloaded the live subrouter service (ops/PATCHES.md §76). Run them with one of:`
	for _, c := range safeDeployTestCommands {
		why += fmt.Sprintf("\n\t%-66s (%s)", c.command, c.where)
	}
	return why
}

// Run by itself on macOS, the harness refuses too, and it does not take a variable's word for a sandbox: it execs launchctl as a case
// would and runs only when that is refused (PATCHES §76.6). Here Linux stands in for the Mac: uname says Darwin, and a stand-in
// sandbox-exec refuses /bin/launchctl, or runs it.
func TestDeployHarnessRefusesAMacOutsideASandbox(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("stands in for macOS on Linux; on a Mac the harness checks its real sandbox")
	}
	id, err := exec.LookPath("id")
	if err != nil {
		t.Fatal(err)
	}
	const one = "laptop-refuses-a-job-loaded-from-another-plist"
	for _, c := range []struct {
		name, env, sandbox string // the stand-in sandbox-exec's body, "" for none on PATH
		runs               bool
	}{
		{"nothing says sandboxed", "", "", false},
		{"no sandbox-exec", "DEPLOY_TESTS_SANDBOX=1", "", false},
		{"a sandbox that runs launchctl", "DEPLOY_TESTS_SANDBOX=1", `shift 2; exec "$@"`, false},
		{"sr-local-ci's word, outside its sandbox", "SR_LOCAL_CI_SANDBOX=1", "", false},
		{"a sandbox that refuses launchctl", "DEPLOY_TESTS_SANDBOX=1", `[ "$3" != /bin/launchctl ] || { echo "sandbox-exec: execvp() of '/bin/launchctl' failed: Operation not permitted" >&2; exit 71; }
shift 2; exec "$@"`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			bin, tmp := t.TempDir(), t.TempDir()
			for name, body := range map[string]string{
				"uname": "echo Darwin",
				// The harness needs the home of `id -un`, and the uid of the Docker run in ops/README.md has no name. root has one on every Linux.
				"id":           fmt.Sprintf(`if [ "$*" = -un ]; then echo root; else exec %q "$@"; fi`, id),
				"sandbox-exec": c.sandbox,
			} {
				if body != "" {
					if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
						t.Fatal(err)
					}
				}
			}
			cmd := exec.Command("bash", "deploy-scripts-test.sh", "="+one)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "TMPDIR="+tmp, "KEEP=", "DEPLOY_TESTS_JOBS=1", "DEPLOY_TESTS_SANDBOX=", "SR_LOCAL_CI_SANDBOX=", c.env)
			out, err := cmd.CombinedOutput()
			left, _ := filepath.Glob(filepath.Join(tmp, "deploy-tests*"))
			if ran := strings.Contains(string(out), "\n  ok   "+one+"\n"); ran != c.runs || (err == nil) != c.runs || !c.runs && len(left) > 0 {
				t.Errorf("the case ran %v (%v), and left %v:\n%s", ran, err, left, out)
			}
		})
	}
}

// A detached run ignores HUP, INT and TERM and outlives the harness that started it. One outlived its folder, lost its stubs and
// drove the real launchctl (2026-11-21, PATCHES §76). So the harness, stopped as a background task is stopped (a signal to its process
// group), kills its detached runs before it removes the folder. DEPLOY_TESTS_HOLD=1 parks laptop-ok's detached run in its kickstart,
// which writes its process group to <folder>/hold.held.
func TestStoppedHarnessKillsItsDetachedRuns(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: it waits in real time")
	}
	requireFence(t)
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			log, err := os.Create(filepath.Join(t.TempDir(), "log"))
			if err != nil {
				t.Fatal(err)
			}
			said := func() string { text, _ := os.ReadFile(log.Name()); return string(text) }
			cmd := exec.Command("bash", "deploy-scripts-test.sh", "=laptop-ok")
			cmd.Env = append(os.Environ(), "DEPLOY_TESTS_JOBS=1", "KEEP=", "TMPDIR="+dir, "DEPLOY_TESTS_HOLD=1")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			cmd.Stdout, cmd.Stderr = log, log
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()

			detached := 0
			for end := time.Now().Add(8 * time.Minute); detached <= 1; time.Sleep(50 * time.Millisecond) { // at a load of 60 it took more than five
				held, _ := filepath.Glob(filepath.Join(dir, "deploy-tests.*", "hold.held"))
				for _, name := range held {
					text, _ := os.ReadFile(name)
					detached, _ = strconv.Atoi(strings.TrimSpace(string(text)))
				}
				if len(done) > 0 || time.Now().After(end) {
					t.Fatalf("the detached run never reached the kickstart:\n%s", said())
				}
			}
			t.Cleanup(func() { _ = syscall.Kill(-detached, syscall.SIGKILL) })

			if err := syscall.Kill(-cmd.Process.Pid, sig); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(2 * time.Minute):
				t.Fatalf("the harness had not ended 2 minutes after %v:\n%s", sig, said())
			}
			// A killed process is gone once init reaps it.
			for end := time.Now().Add(10 * time.Second); syscall.Kill(-detached, 0) == nil; time.Sleep(50 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("the detached run outlived the harness stopped with %v:\n%s", sig, said())
				}
			}
			if left, _ := filepath.Glob(filepath.Join(dir, "deploy-tests.*")); len(left) > 0 {
				t.Errorf("the harness stopped with %v left %v", sig, left)
			}
		})
	}
}

// Every launchctl call that changes the laptop's job is in laptop-deploy-lib.sh's kickstart_job, bootout_and_wait or bootstrap_job,
// which first check that the job is the script's own (PATCHES §76). A call anywhere else skips that check, and a test of the script
// can unload the live service.
func TestLaptopScriptsChangeLaunchdOnlyThroughTheGuard(t *testing.T) {
	changes := regexp.MustCompile(`launchctl\s+(?:(?:asuser|bsexec)\s+\S+\s+\S*)?(?:kickstart|bootout|bootstrap|load|unload|remove|kill|stop|start|enable|disable|submit|reboot)\b`)
	quoted, begins := regexp.MustCompile(`"[^"]*"`), regexp.MustCompile(`^([a-z_]+)\(\) *\{`)
	scripts, _ := filepath.Glob("../macos/*.sh")
	guarded := map[string]int{"kickstart_job": 0, "bootout_and_wait": 0, "bootstrap_job": 0}
	for _, path := range scripts {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		function := ""
		for _, line := range strings.Split(strings.ReplaceAll(string(src), "\\\n", " "), "\n") {
			if m := begins.FindStringSubmatch(line); m != nil {
				function = m[1]
			} else if strings.HasPrefix(line, "}") {
				function = ""
			}
			if strings.HasPrefix(strings.TrimSpace(line), "#") || !changes.MatchString(quoted.ReplaceAllString(line, "")) { // what it says to a person is quoted
				continue
			}
			if _, guard := guarded[function]; guard && filepath.Base(path) == "laptop-deploy-lib.sh" {
				guarded[function]++
				continue
			}
			t.Errorf("%s changes a launchd job outside kickstart_job, bootout_and_wait and bootstrap_job, so it skips their check that the job is this script's own: %s", filepath.Base(path), strings.TrimSpace(line))
		}
	}
	for function, calls := range guarded { // or the pattern matches nothing, and passes every script
		if calls == 0 {
			t.Errorf("found no launchctl call in %s", function)
		}
	}
}

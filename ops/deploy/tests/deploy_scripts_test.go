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
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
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

// Run by itself on macOS, the harness refuses too, and it does not take a
// variable's word for a sandbox: it execs launchctl as a case would and runs
// only when that is refused (PATCHES §76.6). Here Linux stands in for the Mac:
// uname says Darwin, and a stand-in sandbox-exec refuses /bin/launchctl, or
// runs it.
func TestDeployHarnessRefusesAMacOutsideASandbox(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("stands in for macOS on Linux; on a Mac the harness checks its real sandbox")
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	harness := filepath.Join(wd, "deploy-scripts-test.sh")
	realID, err := exec.LookPath("id")
	if err != nil {
		t.Fatal(err)
	}
	const one = "laptop-refuses-a-job-loaded-from-another-plist"
	refusing := `if [ "$3" = /bin/launchctl ]; then echo "sandbox-exec: execvp() of '/bin/launchctl' failed: Operation not permitted" >&2; exit 71; fi
shift 2; exec "$@"`
	for _, c := range []struct {
		name    string
		env     []string
		sandbox string // the stand-in sandbox-exec's body; "" for none on PATH
		filter  []string
		refusal string // "" when the case runs
	}{
		{"nothing says sandboxed", nil, "", []string{"=" + one}, "neither DEPLOY_TESTS_SANDBOX=1 nor SR_LOCAL_CI_SANDBOX=1 is set"},
		{"nothing says sandboxed, every case", nil, "", nil, "neither DEPLOY_TESTS_SANDBOX=1 nor SR_LOCAL_CI_SANDBOX=1 is set"},
		{"DEPLOY_TESTS_SANDBOX=1 with no sandbox-exec", []string{"DEPLOY_TESTS_SANDBOX=1"}, "", []string{"=" + one}, "there is no sandbox-exec on PATH"},
		{"DEPLOY_TESTS_SANDBOX=1 in a sandbox that runs launchctl", []string{"DEPLOY_TESTS_SANDBOX=1"}, `shift 2; exec "$@"`, []string{"=" + one}, "exec of /bin/launchctl was not refused"},
		{"SR_LOCAL_CI_SANDBOX=1 outside sr-local-ci's sandbox", []string{"SR_LOCAL_CI_SANDBOX=1"}, "", []string{"=" + one}, "exec of /bin/launchctl was not refused"},
		{"DEPLOY_TESTS_SANDBOX=1 in a sandbox that refuses launchctl", []string{"DEPLOY_TESTS_SANDBOX=1"}, refusing, []string{"=" + one}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			bin, tmp := t.TempDir(), t.TempDir()
			calls := filepath.Join(bin, "sandbox-calls")
			write := func(name, body string) {
				if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			write("uname", "echo Darwin")
			// With DEPLOY_TESTS_SANDBOX=1 the harness needs the home of `id -un`.
			// The uid of the Docker run in ops/README.md has no passwd entry, so
			// no name; root has one on every Linux.
			write("id", fmt.Sprintf(`if [ "$*" = -un ]; then echo root; else exec %q "$@"; fi`, realID))
			if c.sandbox != "" {
				write("sandbox-exec", fmt.Sprintf("echo \"$*\" >> %q\n%s", calls, c.sandbox))
			}
			cmd := exec.Command("bash", append([]string{harness}, c.filter...)...)
			cmd.Dir = wd
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "TMPDIR="+tmp, "KEEP=",
				"DEPLOY_TESTS_JOBS=1", "DEPLOY_TESTS_SANDBOX=", "SR_LOCAL_CI_SANDBOX=")
			cmd.Env = append(cmd.Env, c.env...)
			out, err := cmd.CombinedOutput()
			text := string(out)
			if c.refusal == "" {
				if err != nil || !strings.Contains(text, "\n  ok   "+one+"\n") {
					t.Fatalf("a sandbox that refuses launchctl was refused (%v):\n%s", err, text)
				}
				ran, _ := os.ReadFile(calls)
				if !strings.Contains(string(ran), "/bin/launchctl version") || !strings.Contains(string(ran), "deploy-laptop.sh") {
					t.Fatalf("the probe and the case's script did not both go through sandbox-exec:\n%s", ran)
				}
				return
			}
			if code := cmd.ProcessState.ExitCode(); code != 2 {
				t.Errorf("exit %d, want 2:\n%s", code, text)
			}
			for _, want := range []string{"refusing to run the deploy script cases on macOS", c.refusal,
				"deploy/docker/test.sh ops ./deploy/tests", "DEPLOY_TESTS_SANDBOX=1 bash ops/deploy/tests/deploy-scripts-test.sh"} {
				if !strings.Contains(text, want) {
					t.Errorf("the refusal lacks %q:\n%s", want, text)
				}
			}
			if left, _ := filepath.Glob(filepath.Join(tmp, "deploy-tests*")); len(left) > 0 || strings.Contains(text, "  ok   ") {
				t.Errorf("a case started before the refusal (%v):\n%s", left, text)
			}
		})
	}
}

// A detached run ignores HUP, INT and TERM and outlives the harness that
// started it. One outlived its test dir, lost its stubs and drove the real
// launchctl (PATCHES §76). So the harness, stopped as a background task is
// stopped (a signal to its process group), kills its detached runs before it
// removes the dir. DEPLOY_TESTS_HOLD=1 parks laptop-ok's detached run in its
// kickstart, which writes its process group to <test dir>/hold.held.
func TestStoppedHarnessKillsItsDetachedRuns(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: it waits in real time")
	}
	requireFence(t)
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	harness := filepath.Join(wd, "deploy-scripts-test.sh")
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			var out syncBuffer
			cmd := exec.Command("bash", harness, "=laptop-ok")
			cmd.Dir = wd
			cmd.Env = append(os.Environ(), "DEPLOY_TESTS_JOBS=1", "KEEP=", "TMPDIR="+dir, "DEPLOY_TESTS_HOLD=1")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			cmd.Stdout, cmd.Stderr = &out, &out
			cmd.WaitDelay = 10 * time.Second
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()

			pgid, err := awaitHeld(dir, heldStall, done)
			if err != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				t.Fatalf("%v:\n%s", err, out.String())
			}
			if pgid <= 1 {
				t.Fatalf("hold.held names process group %d", pgid)
			}
			t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })

			if err := syscall.Kill(-cmd.Process.Pid, sig); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(2 * time.Minute):
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				<-done
				t.Fatalf("the harness had not ended 2 minutes after %v:\n%s", sig, out.String())
			}
			// A killed process is gone once init reaps it.
			for deadline := time.Now().Add(10 * time.Second); syscall.Kill(-pgid, 0) == nil; time.Sleep(50 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("the detached run (process group %d) outlived the harness stopped with %v:\n%s", pgid, sig, out.String())
				}
			}
			if left, _ := filepath.Glob(filepath.Join(dir, "deploy-tests.*")); len(left) > 0 {
				t.Fatalf("the harness stopped with %v left %v", sig, left)
			}
		})
	}
}

// The detached run parks in its kickstart and writes its process group to
// hold.held under dir. A loaded machine can take many minutes to get there: at
// a load near 60, two subtests ran out a fixed 5 minutes in a full run and
// passed alone (PATCHES §76.6). So the wait lasts while the run makes
// progress, a file under dir changing, and gives up once nothing has changed
// for stall.
const heldStall = 3 * time.Minute

func awaitHeld(dir string, stall time.Duration, ended <-chan error) (int, error) {
	last, progress := "", time.Now()
	for {
		if held, _ := filepath.Glob(filepath.Join(dir, "deploy-tests.*", "hold.held")); len(held) == 1 {
			if b, err := os.ReadFile(held[0]); err == nil {
				if pgid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
					return pgid, nil
				}
			}
		}
		select {
		case err := <-ended:
			return 0, fmt.Errorf("the harness ended (%v) before its detached run reached the kickstart", err)
		default:
		}
		if now := treeState(dir); now != last {
			last, progress = now, time.Now()
		} else if time.Since(progress) > stall {
			return 0, fmt.Errorf("the detached run never reached the kickstart: nothing under %s changed for %v", dir, stall)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// How many files are under dir, their total size and their latest change.
func treeState(dir string) string {
	n, size, latest := 0, int64(0), int64(0)
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			n, size = n+1, size+info.Size()
			latest = max(latest, info.ModTime().UnixNano())
		}
		return nil
	})
	return fmt.Sprint(n, size, latest)
}

func TestHeldWaitFollowsTheRunsProgress(t *testing.T) {
	const stall = 1500 * time.Millisecond
	t.Run("a slow run that keeps going", func(t *testing.T) {
		run := filepath.Join(t.TempDir(), "deploy-tests.x")
		if err := os.Mkdir(run, 0o755); err != nil {
			t.Fatal(err)
		}
		go func() {
			// Twice and more the stall in all, each step well inside it.
			for i := 1; i <= 40; i++ {
				_ = os.WriteFile(filepath.Join(run, "log"), []byte(strings.Repeat("x", i)), 0o644)
				time.Sleep(100 * time.Millisecond)
			}
			_ = os.WriteFile(filepath.Join(run, "hold.next"), []byte("4242\n"), 0o644)
			_ = os.Rename(filepath.Join(run, "hold.next"), filepath.Join(run, "hold.held"))
		}()
		if pgid, err := awaitHeld(filepath.Dir(run), stall, nil); err != nil || pgid != 4242 {
			t.Fatalf("awaitHeld = %d, %v; want 4242 from a run that kept going", pgid, err)
		}
	})
	t.Run("a run that stops", func(t *testing.T) {
		run := filepath.Join(t.TempDir(), "deploy-tests.x")
		if err := os.MkdirAll(run, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(run, "log"), []byte("x"), 0o644)
		if _, err := awaitHeld(filepath.Dir(run), stall, nil); err == nil || !strings.Contains(err.Error(), "changed for") {
			t.Fatalf("awaitHeld on a run that stopped: %v, want the stall", err)
		}
	})
	t.Run("a harness that ends first", func(t *testing.T) {
		ended := make(chan error, 1)
		ended <- fmt.Errorf("exit status 1")
		if _, err := awaitHeld(t.TempDir(), stall, ended); err == nil || !strings.Contains(err.Error(), "harness ended") {
			t.Fatalf("awaitHeld after the harness ended: %v", err)
		}
	})
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Every launchctl call that changes a job is in laptop-deploy-lib.sh's
// kickstart_job, bootout_and_wait or bootstrap_job, which first check that the
// job is the script's own (PATCHES §76). A call anywhere else skips that check.
// A call is launchctl, by name or by path, where a command starts: at the
// start of a line, after ; & | ( ) { } ! a backquote or $(, or after a
// keyword; behind any of command, exec, env, nohup, nice, time, sudo and
// timeout with their options, an option's value included, behind launchctl
// asuser or bsexec and its argument, and behind variable assignments, quoted
// or not. Its verb is one that loads, unloads, starts, stops or signals a job,
// or reboot (PATCHES §76.6). A line that ends in a backslash goes on into the
// next.
var (
	launchdChange = regexp.MustCompile(`(?:^|[;&|(){}!` + "`" + `]|\$\(|\b(?:then|do|else|if|elif|while|until)\b)\s*` +
		`(?:(?:[A-Za-z_][A-Za-z0-9_]*=(?:"[^"]*"|'[^']*'|\S*)|"[A-Za-z_][A-Za-z0-9_]*=[^"]*"|'[A-Za-z_][A-Za-z0-9_]*=[^']*'|` +
		`(?:\S*/)?(?:command|exec|env|nohup|nice|time|sudo|timeout)|(?:\S*/)?launchctl\s+(?:asuser|bsexec)\s+\S+|` +
		`-\S+(?:\s+(?:"[^"]*"|'[^']*'|[^-\s]\S*))?|[0-9][0-9.]*[smhd]?)\s+)*` +
		`["']?(?:\S*/)?launchctl["']?\s+["']?(?:kickstart|bootout|bootstrap|load|unload|remove|kill|stop|start|enable|disable|submit|reboot)\b`)
	shellFunc    = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\(\) *\{`)
	guardedCalls = map[string]bool{"kickstart_job": true, "bootout_and_wait": true, "bootstrap_job": true}
)

type launchdCall struct {
	line     int // the first line of the call
	function string
	text     string
}

// Each call in a shell script that changes a launchd job, with the function it
// is in.
func launchdChanges(src string) []launchdCall {
	var calls []launchdCall
	fn := ""
	lines := strings.Split(src, "\n")
	for i := 0; i < len(lines); i++ {
		first, line := i, lines[i]
		for strings.HasSuffix(line, `\`) && i+1 < len(lines) {
			i++
			line = strings.TrimSuffix(line, `\`) + " " + lines[i]
		}
		if m := shellFunc.FindStringSubmatch(line); m != nil {
			fn = m[1]
		} else if strings.HasPrefix(line, "}") {
			fn = ""
		}
		if strings.HasPrefix(strings.TrimSpace(line), "#") || !launchdChange.MatchString(line) {
			continue
		}
		calls = append(calls, launchdCall{first + 1, fn, strings.TrimSpace(line)})
	}
	return calls
}

func TestLaptopScriptsChangeLaunchdOnlyThroughTheGuard(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	scripts, err := filepath.Glob(filepath.Join(wd, "..", "macos", "*.sh"))
	if err != nil || len(scripts) == 0 {
		t.Fatalf("found no laptop scripts beside the harness: %v", err)
	}
	guarded := map[string]bool{}
	for _, path := range scripts {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range launchdChanges(string(src)) {
			if filepath.Base(path) == "laptop-deploy-lib.sh" && guardedCalls[c.function] {
				guarded[c.function] = true
				continue
			}
			t.Errorf("%s:%d changes a launchd job outside kickstart_job, bootout_and_wait and bootstrap_job, so it skips their check that the job is this script's own: %s",
				filepath.Base(path), c.line, c.text)
		}
	}
	// A pattern that matches nothing would pass every script.
	for fn := range guardedCalls {
		if !guarded[fn] {
			t.Errorf("found no launchctl call in %s; the pattern no longer matches laptop-deploy-lib.sh", fn)
		}
	}
}

// Every file the ops tools cite in their messages and comments must be at
// the repo root or under ops/. A document's links go by its own folder.
var citedFile = regexp.MustCompile(`[\w./-]*\w\.(?:md|ya?ml)\b`)

func TestOpsToolsCiteOnlyFilesThatExist(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	ops := filepath.Join(wd, "..", "..")
	root := filepath.Dir(ops)
	exists := func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	}
	cited := 0
	for _, dir := range []string{"bin", "deploy"} {
		err := filepath.WalkDir(filepath.Join(ops, dir), func(path string, d fs.DirEntry, err error) error {
			if d != nil && d.Name() == "tests" { // which make up files
				return fs.SkipDir
			}
			if err != nil || d.IsDir() {
				return err
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for i, line := range strings.Split(string(src), "\n") {
				for _, name := range citedFile.FindAllString(line, -1) {
					cited++
					linked := filepath.Ext(path) == ".md" && exists(filepath.Join(filepath.Dir(path), name))
					if !linked && !exists(filepath.Join(root, name)) && !exists(filepath.Join(ops, name)) {
						rel, _ := filepath.Rel(root, path)
						t.Errorf("%s:%d cites %s, which is neither at the repo root nor under ops/", rel, i+1, name)
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// A pattern that matches nothing would pass every tree.
	if cited == 0 {
		t.Fatal("found no cited file in ops/bin or ops/deploy; the pattern no longer matches")
	}
}

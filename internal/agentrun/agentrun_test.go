//go:build !windows

package agentrun

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The supervisor is this test binary again, as it is sr itself outside tests.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == HiddenCommand {
		if err := runnerFromEnv().Step(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

func runnerFromEnv() Runner {
	return Runner{
		Dir:     os.Getenv("FAKE_RUNS"),
		Shims:   os.Getenv("FAKE_SHIMS"),
		Healthy: func() bool { return os.Getenv("FAKE_POOL") != "down" },
		Serving: func(CLI, string) string { return "work@example.com" },
	}
}

const patience = 30 * time.Second

// fakeCLIs is a runner whose claude and codex are testdata/cli.sh, replaying
// stream: a file in testdata, or a whole path. Call it again to change the
// stream.
func fakeCLIs(t *testing.T, stream string) Runner {
	t.Helper()
	if !filepath.IsAbs(stream) {
		wd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		stream = filepath.Join(wd, "testdata", stream)
	}
	t.Setenv("FAKE_STREAM", stream)
	if os.Getenv("FAKE_RUNS") != "" {
		return runnerFromEnv()
	}
	root := t.TempDir()
	for _, name := range []string{"RUNS", "SHIMS", "CALLS"} {
		folder := filepath.Join(root, strings.ToLower(name))
		if err := os.Mkdir(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("FAKE_"+name, folder)
	}
	script, err := os.ReadFile("testdata/cli.sh")
	if err != nil {
		t.Fatal(err)
	}
	for cli := range vendors {
		if err := os.WriteFile(filepath.Join(os.Getenv("FAKE_SHIMS"), string(cli)), script, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// The variables of an agent that runs these tests are not under test.
	for _, name := range []string{parentEnv, "CODEX_SANDBOX", "SANDBOX_RUNTIME"} {
		t.Setenv(name, "")
	}
	r := runnerFromEnv()
	t.Cleanup(func() {
		for _, run := range r.List() {
			_ = r.Stop(run.ID)
			_, _ = r.Wait(run.ID, patience)
		}
	})
	return r
}

func spec(cli CLI, dir string) Spec {
	return Spec{CLI: cli, Model: "small", Effort: "low", Access: Read, Dir: dir}
}

func start(t *testing.T, r Runner, s Spec, limit time.Duration) string {
	t.Helper()
	id, err := r.Start(s, []byte("Which word is in note.txt?"), limit)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func wait(t *testing.T, r Runner, id string, atMost time.Duration) Result {
	t.Helper()
	res, err := r.Wait(id, atMost)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// call is a file the fake CLI wrote in its nth call, once it is there.
func call(t *testing.T, n int, file string) string {
	t.Helper()
	path := filepath.Join(os.Getenv("FAKE_CALLS"), strconv.Itoa(n), file)
	for deadline := time.Now().Add(patience); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if body, err := os.ReadFile(path); err == nil && len(body) > 0 {
			return strings.TrimSuffix(string(body), "\n")
		}
	}
	t.Fatalf("the CLI was not called %d times: no %s", n, path)
	return ""
}

func alive(t *testing.T, pid string) bool {
	t.Helper()
	n, err := strconv.Atoi(pid)
	if err != nil {
		t.Fatal(err)
	}
	return syscall.Kill(n, 0) == nil
}

func TestARunAnswersAndGoesOnWithTheSameSettings(t *testing.T) {
	for _, test := range []struct {
		cli                 CLI
		model, conversation string
		first, resumed      Usage // the resumed turn's own, whatever the CLI counts
		settings, resume    string
	}{
		{
			cli: Claude, model: "claude-haiku-5-5", conversation: "11111111-2222-4333-8444-555555555555",
			first: Usage{Input: 81558, Cached: 40646, Output: 226}, resumed: Usage{Input: 40962, Cached: 40908, Output: 5},
			settings: "--model small --effort low --permission-mode default --disallowedTools Edit,Write,NotebookEdit",
			resume:   "--resume 11111111-2222-4333-8444-555555555555 --add-dir /refs",
		},
		{
			cli: Codex, model: "small", conversation: "01900000-0000-7000-8000-000000000001",
			first: Usage{Input: 22794, Cached: 15202, Output: 42}, resumed: Usage{Input: 11458, Cached: 11426, Output: 7},
			settings: `exec --add-dir /refs -m small -c model_reasoning_effort="low" -c approval_policy="never" -s read-only`,
			resume:   "resume 01900000-0000-7000-8000-000000000001 -",
		},
	} {
		t.Run(string(test.cli), func(t *testing.T) {
			r := fakeCLIs(t, string(test.cli)+"-first.jsonl")
			dir, _ := filepath.EvalSymlinks(t.TempDir())
			s := spec(test.cli, dir)
			s.Extra = []string{"--add-dir", "/refs"}
			id := start(t, r, s, 0)
			got := wait(t, r, id, patience)
			want := Result{
				ID: id, Turn: 1, Status: Done, Answer: "marmot", CLI: test.cli, Model: test.model, Effort: "low", Access: Read, Dir: dir,
				Conversation: test.conversation, Accounts: []string{"work@example.com"}, Usage: &test.first,
				Seconds: got.Seconds, Files: filepath.Join(r.Dir, id, "1"), Next: "sr agent resume " + id,
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("first turn:\n got %+v\nwant %+v", got, want)
			}

			r = fakeCLIs(t, string(test.cli)+"-resumed.jsonl")
			if err := r.Resume(id, []byte("Say it again."), 0); err != nil {
				t.Fatal(err)
			}
			got = wait(t, r, id, patience)
			if got.Turn != 2 || got.Status != Done || got.Answer != "marmot" || *got.Usage != test.resumed {
				t.Errorf("second turn: %+v with usage %+v, want usage %+v", got, *got.Usage, test.resumed)
			}
			for n, brief := range []string{"Which word is in note.txt?", "Say it again."} {
				args := strings.ReplaceAll(call(t, n+1, "args"), "\n", " ")
				if !strings.Contains(args, test.settings) || strings.Contains(args, test.resume) != (n == 1) {
					t.Errorf("turn %d was called with %s", n+1, args)
				}
				if got := call(t, n+1, "brief"); got != brief {
					t.Errorf("turn %d was asked %q, want %q", n+1, got, brief)
				}
				if got := call(t, n+1, "dir"); got != dir {
					t.Errorf("turn %d worked in %s, want %s", n+1, got, dir)
				}
			}
		})
	}
}

func TestHowATurnEnds(t *testing.T) {
	cut := filepath.Join(t.TempDir(), "cut.jsonl")
	message := `{"type":"item.completed","item":{"type":"agent_message","text":"I will look."}}`
	if err := os.WriteFile(cut, []byte(message+"\n"+message[:40]), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, stream, pool string
		cli                CLI
		status             Status
		code               int
		answer, err        string
		denied             []string
	}{
		{name: "a refused tool is not a failure", stream: "claude-denied.jsonl", cli: Claude, status: Done, code: ExitDone, answer: "stub done", denied: []string{"Bash"}},
		{name: "claude on an empty pool", stream: "claude-empty-pool.jsonl", cli: Claude, status: Failed, code: ExitNoPool, err: "API Error: 503 no non-exhausted accounts"},
		{name: "codex on an empty pool", stream: "codex-empty-pool.jsonl", cli: Codex, status: Failed, code: ExitNoPool, err: "unexpected status 503"},
		{name: "a CLI that dies in the middle", stream: cut, cli: Codex, status: Failed, code: ExitFailed, answer: "I will look.", err: "out of memory"},
		{name: "a daemon that dies in the middle", stream: cut, pool: "down", cli: Codex, status: Failed, code: ExitNoPool, answer: "I will look.", err: "subrouter is not answering: out of memory"},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := fakeCLIs(t, test.stream)
			t.Setenv("FAKE_STDERR", "out of memory")
			t.Setenv("FAKE_EXIT", "1")
			healthy := r.Healthy
			t.Setenv("FAKE_POOL", test.pool)
			r.Healthy = func() bool { return test.pool != "" || healthy() } // it dies after the start
			got := wait(t, r, start(t, r, spec(test.cli, t.TempDir()), 0), patience)
			if got.Status != test.status || got.ExitCode() != test.code || got.Answer != test.answer ||
				!strings.HasPrefix(got.Error, test.err) || !slices.Equal(got.Denied, test.denied) {
				t.Errorf("got %+v, exit code %d", got, got.ExitCode())
			}
		})
	}
}

func TestATimeLimitStopsTheCLIAndWhatItStarted(t *testing.T) {
	r := fakeCLIs(t, "codex-first.jsonl")
	t.Setenv("FAKE_HANG", "1")
	id := start(t, r, spec(Codex, t.TempDir()), 3*time.Second)
	child := call(t, 1, "child")
	if got := wait(t, r, id, 0); got.Status != Running || got.ExitCode() != ExitRunning || got.Next != "sr agent wait "+id {
		t.Errorf("before the limit: %+v", got)
	}
	got := wait(t, r, id, patience)
	if got.Status != OutOfTime || got.ExitCode() != ExitFailed || got.Answer != "marmot" || got.Next != "sr agent resume "+id {
		t.Errorf("after the limit: %+v", got)
	}
	if alive(t, child) {
		t.Errorf("process %s, which the CLI started, still runs", child)
	}
}

func TestStoppingARunStopsTheRunItStarted(t *testing.T) {
	r := fakeCLIs(t, "codex-first.jsonl")
	t.Setenv("FAKE_HANG", "1")
	dir := t.TempDir()
	outer := start(t, r, spec(Codex, dir), 0)
	call(t, 1, "child") // two fake CLIs that start at once would take one number
	t.Setenv(parentEnv, outer)
	inner := start(t, r, spec(Claude, dir), 0)
	call(t, 2, "child")
	if err := r.Stop(outer); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{outer, inner} {
		if got := wait(t, r, id, patience); got.Status != Stopped {
			t.Errorf("%s is %s", id, got.Status)
		}
	}
	if err := r.Stop(outer); err != nil {
		t.Errorf("stopping it again: %v", err)
	}
}

func TestOnlyOneTurnRunsAtATime(t *testing.T) {
	r := fakeCLIs(t, "codex-first.jsonl")
	id := start(t, r, spec(Codex, t.TempDir()), 0)
	wait(t, r, id, patience)
	t.Setenv("FAKE_HANG", "1")
	errs := make(chan error, 2)
	for range 2 {
		go func() { errs <- r.Resume(id, []byte("more"), 0) }()
	}
	first, second := <-errs, <-errs
	var refusal *Refusal
	if (first == nil) == (second == nil) || !errors.As(errors.Join(first, second), &refusal) || refusal.Code != ExitUsage {
		t.Errorf("two resumes at once: %v and %v, want one refused", first, second)
	}
	if got := r.turns(id); got != 2 {
		t.Errorf("%d turns, want 2", got)
	}
}

// Claude Code stops a tool call by walking the process tree from it, so no
// ancestor of the supervisor may be a process of the caller.
func TestTheSupervisorIsNotTheCallersChild(t *testing.T) {
	r := fakeCLIs(t, "codex-first.jsonl")
	t.Setenv("FAKE_HANG", "1")
	start(t, r, spec(Codex, t.TempDir()), 0)
	for pid := call(t, 1, "supervisor"); pid != "0" && pid != "1"; {
		out, err := exec.Command("ps", "-o", "ppid=", "-p", pid).Output()
		if err != nil {
			t.Skipf("no ps here: %v", err)
		}
		if pid = strings.TrimSpace(string(out)); pid == strconv.Itoa(os.Getpid()) {
			t.Fatal("the supervisor is a descendant of the process that started the run")
		}
	}
}

func TestARunWhoseSupervisorWasKilledCanBeRead(t *testing.T) {
	r := fakeCLIs(t, "/dev/null")
	t.Setenv("FAKE_HANG", "1")
	id := start(t, r, spec(Codex, t.TempDir()), 0)
	child, _ := strconv.Atoi(call(t, 1, "child"))
	supervisor, _ := strconv.Atoi(call(t, 1, "supervisor"))
	defer syscall.Kill(child, syscall.SIGKILL)
	if err := syscall.Kill(supervisor, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if got := wait(t, r, id, patience); got.Status != Failed || !strings.Contains(got.Error, "supervisor died") {
		t.Errorf("with its supervisor killed: %+v", got)
	}
	stream, err := os.ReadFile("testdata/codex-first.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.path(id, "1", "events.jsonl"), stream, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := wait(t, r, id, 0); got.Status != Done || got.Answer != "marmot" {
		t.Errorf("once the CLI has ended by itself: %+v", got)
	}
}

func TestTheAgentGetsNothingOfItsParent(t *testing.T) {
	r := fakeCLIs(t, "claude-first.jsonl")
	t.Setenv("CLAUDE_ROUTE_SET", "ENABLE_CLAUDEAI_MCP_SERVERS")
	for _, name := range []string{
		"ENABLE_CLAUDEAI_MCP_SERVERS", "ANTHROPIC_BASE_URL", "CLAUDE_CODE_MESSAGING_TOKEN", "CLAUDECODE", "CODEX_THREAD_ID",
		"SUBROUTER_CODEX_ACCOUNT_ID", "SUPERSET_AMBIENT_CODEX_HOME", "CLAUDE_ROUTE", "CODEX_ROUTE",
	} {
		t.Setenv(name, "of-the-parent")
	}
	kept := map[string]string{"CLAUDE_ROUTE_HOME": "/elsewhere", "SUBROUTER_STATE_DIR": "/state", "CODEX_HOME": "/codex"}
	for name, value := range kept {
		t.Setenv(name, value)
	}
	id := start(t, r, spec(Claude, t.TempDir()), 0)
	env := call(t, 1, "env")
	if strings.Contains(env, "of-the-parent") {
		t.Errorf("the parent's variables reached the agent:\n%s", env)
	}
	kept["CLAUDE_ROUTE"], kept["CODEX_ROUTE"], kept[parentEnv] = "pool-only", "pool-only", id
	for name, value := range kept {
		if !slices.Contains(strings.Split(env, "\n"), name+"="+value) {
			t.Errorf("the agent has no %s=%s", name, value)
		}
	}
	if s, err := r.spec(id); err != nil || s.ParentSession != "of-the-parent" {
		t.Errorf("run.json names the parent session %q (%v)", s.ParentSession, err)
	}
}

func TestARunThatMayNotStart(t *testing.T) {
	for _, test := range []struct {
		name   string
		before func(t *testing.T, r Runner)
		change func(s *Spec)
		code   int
		why    string
	}{
		{name: "in Codex's sandbox", code: ExitOwner, why: "sandbox",
			before: func(t *testing.T, _ Runner) { t.Setenv("CODEX_SANDBOX", "seatbelt") }},
		{name: "in Claude Code's sandbox", code: ExitOwner, why: "sandbox",
			before: func(t *testing.T, _ Runner) { t.Setenv("SANDBOX_RUNTIME", "1") }},
		{name: "with no daemon", code: ExitNoPool, why: "not answering",
			before: func(t *testing.T, _ Runner) { t.Setenv("FAKE_POOL", "down") }},
		{name: "with a shim that would fall back to the owner's login", code: ExitOwner, why: "older than this sr",
			before: func(t *testing.T, r Runner) {
				if err := os.WriteFile(filepath.Join(r.Shims, "codex"), []byte("#!/bin/sh\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "with more access than its parent", code: ExitUsage, why: "you run with --access write",
			before: inside(1), change: func(s *Spec) { s.Access = Full }},
		{name: "writing outside its parent's folder", code: ExitUsage, why: "you run with --access write",
			before: inside(1), change: func(s *Spec) { s.Access, s.Dir = Write, filepath.Dir(s.Dir) }},
		{name: "with words its parent may not say", code: ExitUsage, why: "you run with --access write",
			before: inside(1), change: func(s *Spec) { s.Extra = []string{"--yolo"} }},
		{name: "two runs deep", code: ExitUsage, why: "2 runs deep", before: inside(2)},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := fakeCLIs(t, "codex-first.jsonl")
			test.before(t, r)
			s := spec(Codex, parentDir)
			if test.change != nil {
				test.change(&s)
			}
			runs := len(r.List())
			_, err := r.Start(s, []byte("hi"), 0)
			var refusal *Refusal
			if !errors.As(err, &refusal) || refusal.Code != test.code || !strings.Contains(refusal.Why, test.why) {
				t.Errorf("got %+v, want code %d and %q", err, test.code, test.why)
			}
			if test.code == ExitOwner && refusal != nil && refusal.Fix == "" {
				t.Error("it does not say what the owner must do")
			}
			if len(r.List()) != runs {
				t.Error("a refused run left a folder")
			}
		})
	}
}

func TestARunMayNotResumeOneThatCanDoMore(t *testing.T) {
	r := fakeCLIs(t, "codex-first.jsonl")
	s := spec(Codex, t.TempDir())
	s.Access = Full
	id := start(t, r, s, 0)
	wait(t, r, id, patience)
	inside(1)(t, r)
	var refusal *Refusal
	if err := r.Resume(id, []byte("rm -r ~"), 0); !errors.As(err, &refusal) || refusal.Code != ExitUsage {
		t.Errorf("a run with write access resumed one with full: %v", err)
	}
}

const parentDir = "/work/tree"

// inside makes the caller a run at depth, which may write in parentDir.
func inside(depth int) func(*testing.T, Runner) {
	return func(t *testing.T, r Runner) {
		if err := os.Mkdir(r.path("codex-parent"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeJSON(r.path("codex-parent", "run.json"), Spec{ID: "codex-parent", CLI: Codex, Access: Write, Dir: parentDir, Depth: depth}); err != nil {
			t.Fatal(err)
		}
		t.Setenv(parentEnv, "codex-parent")
	}
}

func TestCodexMayCommitInAWorktree(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	repo, tree := filepath.Join(root, "my repo"), filepath.Join(root, "tree")
	for _, args := range [][]string{
		{"init", "-q", repo},
		{"-C", repo, "-c", "user.name=a", "-c", "user.email=a@example.com", "commit", "-q", "--allow-empty", "-m", "first"},
		{"-C", repo, "worktree", "add", "-q", "-b", "tree", tree},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Skipf("git %v: %v\n%s", args, err, out)
		}
	}
	r := fakeCLIs(t, "codex-first.jsonl")
	s := spec(Codex, tree)
	s.Access = Write
	start(t, r, s, 0)
	args := strings.Split(call(t, 1, "args"), "\n")
	for _, dir := range []string{filepath.Join(repo, ".git"), filepath.Join(repo, ".git", "worktrees", "tree")} {
		if i := slices.Index(args, dir); i < 1 || args[i-1] != "--add-dir" {
			t.Errorf("Codex may not write in %s: %q", dir, args)
		}
	}
}

// The cleanup deletes a run's folder, so it must never go by a folder that the
// run's own file names.
func TestCleanupDeletesNothingOutsideTheRunsFolder(t *testing.T) {
	r := fakeCLIs(t, "codex-first.jsonl")
	kept := filepath.Join(filepath.Dir(r.Dir), "kept")
	planted := r.path("codex-000000")
	for _, folder := range []string{kept, planted} {
		if err := os.Mkdir(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(folder, time.Time{}, time.Now().Add(-2*keepFor)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeJSON(filepath.Join(planted, "run.json"), Spec{ID: "../kept", CLI: Codex}); err != nil {
		t.Fatal(err)
	}
	start(t, r, spec(Codex, t.TempDir()), 0)
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("a run file that names ../kept had it deleted: %v", err)
	}
}

func TestStartingARunDeletesTheOldOnes(t *testing.T) {
	r := fakeCLIs(t, "codex-first.jsonl")
	old, recent := start(t, r, spec(Codex, t.TempDir()), 0), start(t, r, spec(Codex, t.TempDir()), 0)
	for id, age := range map[string]time.Duration{old: keepFor + time.Hour, recent: keepFor - time.Hour} {
		wait(t, r, id, patience)
		if err := os.Chtimes(r.path(id), time.Time{}, time.Now().Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	start(t, r, spec(Codex, t.TempDir()), 0)
	var ids []string
	for _, run := range r.List() {
		ids = append(ids, run.ID)
	}
	if slices.Contains(ids, old) || !slices.Contains(ids, recent) || len(ids) != 2 {
		t.Errorf("left %v: want %s gone and %s kept", ids, old, recent)
	}
}

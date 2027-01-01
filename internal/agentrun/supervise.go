package agentrun

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// HiddenCommand is the first word of the program that runs Runner.Step.
	HiddenCommand = "__agent"

	accountEvery = 10 * time.Second
	killGrace    = 10 * time.Second // between asking a CLI to stop and forcing it
)

// step is this program again, as one of the two steps that put a turn's
// supervisor out of its caller's reach: detach starts supervise and ends.
// Claude Code stops a tool call by walking the process tree, and a new session
// alone does not hide a child from that. With two steps no process of the
// caller is the supervisor's parent.
func step(lock, stderr *os.File, args ...string) *exec.Cmd {
	self, _ := os.Executable()
	cmd := exec.Command(self, append([]string{HiddenCommand}, args...)...)
	cmd.ExtraFiles, cmd.Stderr = []*os.File{lock}, stderr
	return cmd
}

// Step runs a hidden step: detach or supervise, the run, and the time limit.
func (r Runner) Step(args []string) error {
	if len(args) != 3 {
		return errors.New(HiddenCommand + " is internal to sr agent")
	}
	lock := inheritedLock()
	defer lock.Close()
	if args[0] == "detach" {
		supervisor := step(lock, os.Stderr, "supervise", args[1], args[2])
		inOwnSession(supervisor)
		return supervisor.Start()
	}
	s, err := r.spec(args[1])
	if err != nil {
		return err
	}
	limit, err := time.ParseDuration(args[2])
	if err != nil {
		return err
	}
	return r.supervise(s, r.turns(s.ID), limit)
}

// supervise runs turn n from its start to its result.json.
func (r Runner) supervise(s Spec, n int, limit time.Duration) error {
	started := time.Now()
	var cut Status
	var accounts []string
	if vendors[s.CLI].own != nil {
		defer s.Account.Chat()()
	}
	child, err := r.launch(s, n)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	} else {
		cut, accounts = r.watch(s, n, child, limit)
	}
	turn := r.path(s.ID, strconv.Itoa(n))
	res := r.result(s, n, cut, cmp.Or(tail(filepath.Join(turn, "stderr.log")),
		fmt.Sprintf("%s ended with no answer (%s)", s.CLI, child.ProcessState)))
	if own := vendors[s.CLI].own; own != nil {
		own.ended(s, &res)
		if s.Account != "" {
			accounts = []string{s.Account.String()}
		}
	} else if res.Status == Failed && !r.Healthy() {
		res.Error = poolDown + ": " + res.Error
	}
	res.Accounts, res.Seconds = accounts, math.Round(time.Since(started).Seconds()*10)/10
	return writeJSON(filepath.Join(turn, "result.json"), res)
}

// launch starts the CLI in a session of its own, so that it can be stopped
// with everything it started.
func (r Runner) launch(s Spec, n int) (*exec.Cmd, error) {
	child := exec.Command(r.program(s.CLI), vendors[s.CLI].args(s, r.conversation(s, n-1))...)
	turn := r.path(s.ID, strconv.Itoa(n))
	brief, err := os.Open(filepath.Join(turn, "brief.md"))
	if err != nil {
		return child, err
	}
	defer brief.Close()
	events, err := os.OpenFile(filepath.Join(turn, "events.jsonl"), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return child, err
	}
	defer events.Close()
	child.Dir, child.Env = s.Dir, s.Account.Env(childEnv(s.ID))
	child.Stdin, child.Stdout, child.Stderr = brief, events, os.Stderr
	inOwnSession(child)
	return child, child.Start()
}

// watch waits for the CLI to end, or ends it: cut is why. It notes the
// accounts meanwhile, because the daemon forgets a session within hours.
func (r Runner) watch(s Spec, n int, child *exec.Cmd, limit time.Duration) (cut Status, accounts []string) {
	exited := make(chan struct{})
	go func() {
		_ = child.Wait()
		close(exited)
	}()
	var timeUp <-chan time.Time
	if limit > 0 {
		timeUp = time.After(limit)
	}
	conversation := ""
	note := func() {
		if vendors[s.CLI].own != nil {
			return
		}
		if conversation == "" {
			conversation = r.observe(s, n).Conversation
		}
		if conversation == "" {
			return
		}
		if account := r.Serving(s.CLI, conversation); account != "" && (accounts == nil || accounts[len(accounts)-1] != account) {
			accounts = append(accounts, account)
		}
	}
	defer note()
	for poll, notes := time.Tick(pollEvery), time.Tick(accountEvery); cut == ""; {
		select {
		case <-exited:
			return "", accounts
		case <-timeUp:
			cut = OutOfTime
		case <-notes:
			note()
		case <-poll:
			if _, err := os.Stat(r.path(s.ID, strconv.Itoa(n), "stop")); err == nil {
				cut = Stopped
			}
		}
	}
	for _, other := range r.List() {
		if other.Parent == s.ID {
			_ = r.Stop(other.ID)
		}
	}
	killSession(child.Process, exited)
	return cut, accounts
}

// parents matches the variables that hold a parent agent's session, messaging
// token, route or terminal, and machine the few of them that say where this
// machine keeps the pool.
var (
	parents = regexp.MustCompile(`^(ANTHROPIC_|ANTIGRAVITY_|CLAUDE_CODE_|CLAUDE_ROUTE|CODEX_ROUTE|CODEX_SANDBOX|PARADEV_|SUBROUTER_|SUPERSET_)|` +
		`^(CLAUDECODE|CLAUDE_EFFORT|CLAUDE_PID|CODEX_CI|CODEX_PERMISSION_PROFILE|CODEX_SESSION_ID|CODEX_THREAD_ID|CODEX_TOOL_CALL_ID)$`)
	machine = regexp.MustCompile(`^(CLAUDE_ROUTE_(HOME|PLIST|SOCKET|TCP)|SUBROUTER_STATE_DIR)$`)
)

// childEnv is what a new terminal would hold, and the route: the pool or
// nothing. CLAUDE_ROUTE_SET lists what a route shim set for the parent.
func childEnv(id string) []string {
	routed := strings.Fields(os.Getenv("CLAUDE_ROUTE_SET"))
	env := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return slices.Contains(routed, name) || parents.MatchString(name) && !machine.MatchString(name)
	})
	return append(env, "CLAUDE_ROUTE=pool-only", "CODEX_ROUTE=pool-only", parentEnv+"="+id)
}

// tail is the end of a log, enough to say what went wrong.
func tail(path string) string {
	log, _ := os.ReadFile(path)
	text := strings.TrimSpace(string(log))
	return strings.ToValidUTF8(text[max(0, len(text)-600):], "")
}

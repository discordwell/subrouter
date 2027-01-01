package agentrun

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/discordwell/subrouter/internal/fsutil"
)

const (
	parentEnv = "SR_AGENT_PARENT" // the run an agent is, for the runs it starts
	maxDepth  = 2                 // you start a run, it starts one, and that one starts none

	pollEvery = 200 * time.Millisecond
	keepFor   = 30 * 24 * time.Hour
)

var errHeld = errors.New("the turn is still running")

// Runner starts and reads runs.
type Runner struct {
	Dir   string // one folder per run
	Shims string // claude-route's claude and codex, which send a launch to the pool

	// Healthy reports whether the pool answers.
	Healthy func() bool
	// Serving names the account that serves a conversation now, or is empty.
	Serving func(cli CLI, conversation string) string
}

// Start begins a run with the settings the caller chose in s, and returns its
// id. The agent goes on when the caller ends. A limit of 0 is none.
func (r Runner) Start(s Spec, brief []byte, limit time.Duration) (id string, err error) {
	s.Depth = 1
	if parent, err := r.spec(os.Getenv(parentEnv)); err == nil {
		s.Parent, s.Depth = parent.ID, parent.Depth+1
		if s.Depth > maxDepth {
			return "", misuse("you are %d runs deep already (%s). Do this part yourself, or report that it needs another agent", maxDepth, parent.ID)
		}
	}
	if err := r.ready(&s); err != nil {
		return "", err
	}
	r.expire()
	unique := make([]byte, 3)
	_, _ = rand.Read(unique)
	s.ID = string(s.CLI) + "-" + hex.EncodeToString(unique)
	s.ParentSession = cmp.Or(os.Getenv("CODEX_THREAD_ID"), os.Getenv("CLAUDE_CODE_SESSION_ID"), os.Getenv("ANTIGRAVITY_CONVERSATION_ID"))
	s.Created = time.Now().UTC().Truncate(time.Second)
	if err := os.MkdirAll(r.Dir, 0o700); err != nil {
		return "", err
	}
	if err := os.Mkdir(r.path(s.ID), 0o700); err != nil {
		return "", err
	}
	if err := writeJSON(r.path(s.ID, "run.json"), s); err != nil {
		return "", err
	}
	return s.ID, r.begin(s, brief, limit)
}

// Resume asks the same conversation something more, with the same settings.
func (r Runner) Resume(id string, brief []byte, limit time.Duration) error {
	s, err := r.spec(id)
	if err != nil {
		return err
	}
	if err := r.ready(&s); err != nil {
		return err
	}
	return r.begin(s, brief, limit)
}

// Wait returns how the run's last turn stands, once that turn has ended or
// atMost has passed.
func (r Runner) Wait(id string, atMost time.Duration) (Result, error) {
	s, err := r.spec(id)
	if err != nil {
		return Result{}, err
	}
	until := time.Now().Add(atMost)
	for held(r.path(id, "lock")) && time.Now().Before(until) {
		time.Sleep(pollEvery)
	}
	running := held(r.path(id, "lock")) // before the result: a supervisor writes it and then lets go
	n := r.turns(id)
	var ended Result
	switch {
	case readJSON(r.path(id, strconv.Itoa(n), "result.json"), &ended) == nil:
		return ended, nil
	case running:
		return r.result(s, n, Running, ""), nil
	}
	return r.result(s, n, "", "its supervisor died; the CLI may still be working"), nil
}

// Stop asks for the run's turn to be stopped, and does not wait for that.
func (r Runner) Stop(id string) error {
	if _, err := r.spec(id); err != nil || !held(r.path(id, "lock")) {
		return err
	}
	return os.WriteFile(r.path(id, strconv.Itoa(r.turns(id)), "stop"), nil, 0o600)
}

// List is every run, the oldest first.
func (r Runner) List() []Spec {
	folders, _ := os.ReadDir(r.Dir)
	var runs []Spec
	for _, folder := range folders {
		if s, err := r.spec(folder.Name()); err == nil {
			runs = append(runs, s)
		}
	}
	slices.SortFunc(runs, func(a, b Spec) int { return a.Created.Compare(b.Created) })
	return runs
}

// allows reports whether a run may use another: one that can do no more than it
// can itself.
func (parent Spec) allows(s Spec) bool {
	level := func(a Access) int { return slices.Index(AccessLevels, a) }
	below, err := filepath.Rel(parent.Dir, s.Dir)
	inside := err == nil && filepath.IsLocal(below)
	return parent.Access == Full ||
		level(s.Access) <= level(parent.Access) && len(s.Extra) == 0 && (s.Access == Read || inside)
}

// ready refuses a turn that its caller may not have, or that could not reach
// the pool.
func (r Runner) ready(s *Spec) error {
	if parent, err := r.spec(os.Getenv(parentEnv)); err == nil && !parent.allows(*s) {
		return misuse("you run with --access %s in %s, so what you start may not have a wider one, write elsewhere, or take words after --", parent.Access, parent.Dir)
	}
	const blocked = "this shell is inside a sandbox that blocks the pool. With the fix in place, type sr agent alone on its line: -f brief.md, and no <, | or &&"
	if os.Getenv("CODEX_SANDBOX") != "" {
		return &Refusal{ExitOwner, blocked, `add to ~/.codex/rules/default.rules: prefix_rule(pattern=["sr", "agent"], decision="allow")`}
	}
	if os.Getenv("SANDBOX_RUNTIME") != "" { // Claude Code's
		return &Refusal{ExitOwner, blocked, `add to ~/.claude/settings.json: "sr agent *" in sandbox.excludedCommands and "Bash(sr agent *)" in permissions.allow`}
	}
	if own := vendors[s.CLI].own; own != nil {
		return own.ready(s)
	}
	// A shim from before pool-only goes by its mode file, which can say the
	// owner's own login.
	path := r.program(s.CLI)
	if shim, err := os.ReadFile(path); err != nil || !bytes.Contains(shim, []byte("pool-only")) {
		return &Refusal{ExitOwner, path + " is missing or older than this sr, so nothing would hold " + string(s.CLI) + " to the pool", "claude-route install"}
	}
	if !r.Healthy() {
		return &Refusal{ExitNoPool, poolDown + ". Nothing was started: a run never falls back to your own login", ""}
	}
	return nil
}

// program is what starts a CLI.
func (r Runner) program(cli CLI) string {
	if own := vendors[cli].own; own != nil {
		return own.program
	}
	return filepath.Join(r.Shims, string(cli))
}

// begin claims the run's next turn and starts its supervisor.
func (r Runner) begin(s Spec, brief []byte, limit time.Duration) error {
	lock, err := takeLock(r.path(s.ID, "lock"))
	if errors.Is(err, errHeld) {
		return misuse("%s is still running. sr agent wait %s", s.ID, s.ID)
	}
	if err != nil {
		return err
	}
	defer lock.Close() // the supervisor's own copy keeps the lock
	n := r.turns(s.ID) + 1
	if n > 1 && r.conversation(s, n-1) == "" {
		return misuse("%s never got a conversation, so there is nothing to resume. Start a new run", s.ID)
	}
	turn := r.path(s.ID, strconv.Itoa(n))
	if err := os.Mkdir(turn, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(turn, "brief.md"), append([]byte(vendors[s.CLI].told[s.Access]), brief...), 0o600); err != nil {
		return err
	}
	stderr, err := os.OpenFile(filepath.Join(turn, "stderr.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer stderr.Close()
	return step(lock, stderr, "detach", s.ID, limit.String()).Run()
}

// result is how turn n stands, from its files. status is Running, or why the
// turn was cut short, or empty for a CLI that ended by itself. silence is the
// error of one that reported no answer and no error.
func (r Runner) result(s Spec, n int, status Status, silence string) Result {
	res := r.observe(s, n)
	if res.Conversation = r.conversation(s, n); res.Conversation != "" {
		res.Next = "sr agent resume " + s.ID
	}
	for before := n - 1; vendors[s.CLI].threadUsage && res.Usage != nil && before > 0; before-- {
		if u := r.observe(s, before).Usage; u != nil {
			res.Usage = &Usage{Input: res.Usage.Input - u.Input, Cached: res.Usage.Cached - u.Cached, Output: res.Usage.Output - u.Output}
			break
		}
	}
	switch {
	case status == Running:
		res.Status, res.Next = Running, "sr agent wait "+s.ID
		if events, err := os.Stat(filepath.Join(res.Files, "events.jsonl")); err == nil {
			res.QuietSeconds = int(time.Since(events.ModTime()).Seconds())
		}
	case status == OutOfTime:
		res.Status, res.Error = OutOfTime, "stopped at its time limit"
	case status != "":
		res.Status = status
	case res.Status == "", res.Status == Done && res.Answer == "":
		res.Status, res.Error = Failed, silence
	}
	return res
}

// observe is what turn n's event stream has said so far. A last line cut short
// by a kill has no newline, and is left out.
func (r Runner) observe(s Spec, n int) Result {
	res := Result{ID: s.ID, Turn: n, CLI: s.CLI, Model: s.Model, Effort: s.Effort, Access: s.Access, Dir: s.Dir,
		Files: r.path(s.ID, strconv.Itoa(n))}
	events, err := os.Open(filepath.Join(res.Files, "events.jsonl"))
	if err != nil {
		return res
	}
	defer events.Close()
	for lines := bufio.NewReader(events); ; {
		line, err := lines.ReadBytes('\n')
		if err != nil {
			return res
		}
		res.Waiting = ""
		vendors[s.CLI].read(line, &res)
	}
}

// conversation is the vendor's id for the run's conversation, from turn n or
// the last one before it that has it.
func (r Runner) conversation(s Spec, n int) string {
	for ; n > 0; n-- {
		if id := r.observe(s, n).Conversation; id != "" {
			return id
		}
	}
	return ""
}

// expire deletes the runs that were last asked something before keepFor.
func (r Runner) expire() {
	for _, s := range r.List() {
		folder, err := os.Stat(r.path(s.ID))
		if err == nil && time.Since(folder.ModTime()) > keepFor && !held(r.path(s.ID, "lock")) {
			_ = os.RemoveAll(r.path(s.ID))
		}
	}
}

func (r Runner) spec(id string) (s Spec, err error) {
	if filepath.Base(id) != id || readJSON(r.path(id, "run.json"), &s) != nil || s.ID != id {
		return Spec{}, misuse("no run %q here. sr agent list", id)
	}
	return s, nil
}

// turns is how many turns the run has had, the running one included.
func (r Runner) turns(id string) (n int) {
	for {
		if _, err := os.Stat(r.path(id, strconv.Itoa(n+1))); err != nil {
			return n
		}
		n++
	}
}

func (r Runner) path(id string, names ...string) string {
	return filepath.Join(append([]string{r.Dir, id}, names...)...)
}

func readJSON(path string, into any) error {
	body, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, into)
}

func writeJSON(path string, value any) error {
	body, err := json.MarshalIndent(value, "", " ")
	if err != nil {
		return err
	}
	return fsutil.ReplaceFile(path, body, 0o600)
}

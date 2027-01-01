// Package agentrun starts another vendor's agent CLI, unmodified, and turns
// its event stream into one result. A run is one conversation and one folder;
// each turn of it is one process and one subfolder:
//
//	<id>/run.json          the settings, written once
//	<id>/lock              held by the turn's supervisor for as long as it lives
//	<id>/<n>/brief.md      what the agent was asked
//	<id>/<n>/events.jsonl  the CLI's own event stream, untouched
//	<id>/<n>/stderr.log
//	<id>/<n>/stop          asks the supervisor to stop the turn
//	<id>/<n>/result.json   written once, last
//
// A turn is running while the lock is held, so nothing here trusts a process
// id, which may have been reused. The result comes from the event stream and
// not from the exit code: Claude Code exits 0 after a refused tool, and Codex
// exits 1 both when it is killed and when it fails.
package agentrun

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/agy"
)

// CLI is an agent program this package can start.
type CLI string

const (
	Claude CLI = "claude"
	Codex  CLI = "codex"
	Gemini CLI = "gemini" // Google's program is called agy
)

// vendor is everything that differs between the CLIs.
type vendor struct {
	// args is the command line of one turn. conversation is empty on the first.
	args func(s Spec, conversation string) []string
	// read adds one line of the event stream to the result. It sets the status
	// when the CLI reports the end of its turn. A field the CLI has renamed
	// reads as zero, so a new version costs a detail and not the answer.
	read func(line []byte, r *Result)
	// threadUsage marks a CLI that counts the tokens of the whole conversation
	// and not of the turn.
	threadUsage bool
	// told goes before each brief: what the agent has to know of its access and its CLI does not tell it. Claude Code and Codex do.
	told map[Access]string
	// own is set for a CLI that runs on the login that it has itself, past the pool.
	own *own
}

type own struct {
	program string
	// ready refuses a turn that could not be served now, or that could do more than its access says. For a new run it chooses the
	// account.
	ready func(s *Spec) error
	// ended adds to the result of a turn what the CLI does not say itself.
	ended func(s Spec, r *Result)
}

// vendors is where another CLI joins: a file like claude.go, and a line here.
var vendors = map[CLI]vendor{Claude: claude, Codex: codex, Gemini: gemini}

// Access is what the agent's shell commands and edit tools may change.
type Access string

const (
	Read  Access = "read"  // nothing
	Write Access = "write" // files under Dir, and commits there; no network from shell commands
	Full  Access = "full"  // whatever the user may
)

// AccessLevels is every level, the narrowest first.
var AccessLevels = []Access{Read, Write, Full}

// Status is how a turn stands.
type Status string

const (
	Running   Status = "running"
	Done      Status = "done"
	Failed    Status = "failed"
	Stopped   Status = "stopped"     // by sr agent stop
	OutOfTime Status = "out_of_time" // by --limit
)

// Spec is a run's settings (run.json). Every resume passes all of them again,
// because the CLIs forget: Codex drops the sandbox, model and effort, and
// Claude Code the effort.
type Spec struct {
	ID     string `json:"id"` // "codex-632989"
	CLI    CLI    `json:"cli"`
	Model  string `json:"model"`
	Effort string `json:"effort"`
	Access Access `json:"access"`
	Dir    string `json:"dir"` // absolute, with no symlink in it
	// Account is Gemini's, whose folder has the conversation. It is "" for agy's own login where there was no other.
	Account       agy.Account `json:"account,omitempty"`
	Extra         []string    `json:"extra,omitempty"`          // more words for the CLI, passed as they are
	Parent        string      `json:"parent,omitempty"`         // the run that started this one
	ParentSession string      `json:"parent_session,omitempty"` // the Claude session or Codex thread that did
	Depth         int         `json:"depth"`
	Created       time.Time   `json:"created"`
}

// Usage counts a turn's tokens the same way for every vendor: Input holds the
// cached part too, and Output the reasoning.
type Usage struct {
	Input  int64 `json:"input"`
	Cached int64 `json:"cached"`
	Output int64 `json:"output"`
}

// Result is what sr agent prints, and result.json once the turn has ended.
type Result struct {
	ID           string   `json:"id"`
	Turn         int      `json:"turn"`
	Status       Status   `json:"status"`
	Answer       string   `json:"answer,omitempty"` // the last message, also of a turn that was cut short
	Error        string   `json:"error,omitempty"`
	CLI          CLI      `json:"cli"`
	Model        string   `json:"model"`
	Effort       string   `json:"effort"`
	Access       Access   `json:"access"`
	Dir          string   `json:"dir"`
	Conversation string   `json:"conversation,omitempty"`  // the vendor's own id for it
	Accounts     []string `json:"accounts,omitempty"`      // in serving order, as sr status names them
	Usage        *Usage   `json:"usage,omitempty"`         // this turn's own
	Seconds      float64  `json:"seconds,omitempty"`       // how long the turn took
	Denied       []string `json:"denied,omitempty"`        // Claude and Gemini: the tools it was refused
	Waiting      string   `json:"waiting,omitempty"`       // the CLI's last word is that it retries, and why
	QuietSeconds int      `json:"quiet_seconds,omitempty"` // while it runs: since its last event
	Files        string   `json:"files"`
	Next         string   `json:"next,omitempty"` // the line to type next

	step int    // Gemini: the message that Answer is a part of
	tool string // Gemini: what it called last since that message
}

// The exit codes of sr agent.
const (
	ExitDone    = 0
	ExitFailed  = 1  // or stopped
	ExitUsage   = 2  // the caller's mistake
	ExitRunning = 3  // still running
	ExitOwner   = 4  // the owner must do something first
	ExitNoPool  = 75 // the pool is down or empty, or Google's limit is used up: try later
)

const (
	poolDown = "subrouter is not answering"
	usedUp   = "limit is used up"
)

// noPool are the words of an error that passes: the daemon's when no account
// has quota left, the route shims' for no daemon and for no Codex account, and
// ours for Google's limits.
var noPool = []string{poolDown, "no non-exhausted", "subrouter has no Codex account", usedUp}

func (r Result) ExitCode() int {
	switch {
	case r.Status == Done:
		return ExitDone
	case r.Status == Running:
		return ExitRunning
	case slices.ContainsFunc(noPool, func(words string) bool { return strings.Contains(r.Error, words) }):
		return ExitNoPool
	}
	return ExitFailed
}

// Refusal is a run that was not started. Fix, when set, is what the owner must
// do first.
type Refusal struct {
	Code     int
	Why, Fix string
}

func (r *Refusal) Error() string { return r.Why }

func misuse(format string, args ...any) error {
	return &Refusal{Code: ExitUsage, Why: fmt.Sprintf(format, args...)}
}

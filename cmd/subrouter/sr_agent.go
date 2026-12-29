package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agentrun"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
)

// sr agent (PATCHES §144) starts another vendor's agent through the pool and
// prints one JSON object. internal/agentrun does the work; this file is its
// flags, its help and its two questions to the daemon.

const agentHelp = `sr agent: start another agent and get its answer as JSON

  sr agent claude|codex -m MODEL -e EFFORT -f BRIEF.md [options] [-- CLI words]
  sr agent resume ID -f NEXT.md     go on with the same conversation and settings
  sr agent wait ID [--for 9m]       wait for it, then print the result
  sr agent stop ID                  stop it, and any agent it started
  sr agent list                     the last 20

Options
  -f FILE           the brief. Without it the brief is read from standard input
  -C DIR            where the agent works (default: here)
  --access LEVEL    read   change nothing (default)
                    write  change files in DIR and commit there; no network
                    full   whatever you may do
  --limit 30m       stop it after this long (default: no limit)
  --detach          print the ID and return at once
  -- WORDS          passed to the CLI as they are, on every turn: -- -i mock.png

A run goes on when your tool call ends or is stopped. After 9 minutes the
command returns "status": "running" with exit code 3. Then: sr agent wait ID

Exit codes: 0 done, 1 failed or stopped, 2 wrong use, 3 still running,
4 the owner must do something first, 75 the pool is down or empty.

Both use the pool, never your own login.
Inside a sandbox, type the command alone on its line: no <, | or &&.
For another agent of your own kind, your own subagent tool is cheaper.
`

// agentPatience is how long a command waits for an agent: under the 10 minutes
// after which Claude Code ends a tool call.
const agentPatience = 9 * time.Minute

func (r srRunner) agent(args []string) error {
	if len(args) == 0 || oneOf(args[0], "help", "-h", "--help") {
		_, err := io.WriteString(r.out, agentHelp)
		return err
	}
	runs := r.agentRunner()
	if args[0] == "list" {
		return printAgentRuns(r.out, runs)
	}
	command, err := parseAgentCommand(args)
	var result agentrun.Result
	if err == nil {
		result, err = r.runAgentCommand(runs, command)
	}
	if err != nil {
		refusal := &agentrun.Refusal{Code: agentrun.ExitFailed, Why: err.Error()}
		errors.As(err, &refusal)
		return printAgentJSON(r.out, struct {
			Status string `json:"status"`
			Error  string `json:"error"`
			Fix    string `json:"fix,omitempty"` // what the owner must do first
		}{"not_started", refusal.Why, refusal.Fix}, refusal.Code)
	}
	code := result.ExitCode()
	if command.verb == "stop" && code != agentrun.ExitRunning {
		code = agentrun.ExitDone // to stop it is what was asked
	}
	return printAgentJSON(r.out, result, code)
}

// agentCommand is a parsed command line.
type agentCommand struct {
	verb     string
	spec     agentrun.Spec // claude and codex: the new run
	id       string        // resume, wait and stop: the run
	brief    string        // a file, or empty for standard input
	limit    time.Duration // stop the agent after it
	patience time.Duration // return after it, whatever the agent does
}

func parseAgentCommand(args []string) (agentCommand, error) {
	c := agentCommand{verb: args[0], patience: agentPatience}
	args = args[1:]
	misuse := func(format string, args ...any) (agentCommand, error) {
		return c, &agentrun.Refusal{Code: agentrun.ExitUsage, Why: fmt.Sprintf(format, args...) + ". See sr agent help"}
	}
	flags := flag.NewFlagSet(c.verb, flag.ContinueOnError)
	flags.SetOutput(io.Discard)

	switch c.verb {
	case "claude", "codex":
		c.spec = agentrun.Spec{CLI: agentrun.CLI(c.verb), Access: agentrun.Read}
		if i := slices.Index(args, "--"); i >= 0 {
			args, c.spec.Extra = args[:i], args[i+1:]
		}
		flags.StringVar(&c.spec.Model, "m", "", "")
		flags.StringVar(&c.spec.Effort, "e", "", "")
		flags.StringVar(&c.spec.Dir, "C", ".", "")
		flags.Func("access", "", func(level string) error {
			c.spec.Access = agentrun.Access(level)
			if !slices.Contains(agentrun.AccessLevels, c.spec.Access) {
				return errors.New("it is read, write or full")
			}
			return nil
		})
	case "resume", "wait", "stop":
		if len(args) == 0 || strings.HasPrefix(args[0], "-") {
			return misuse("which run? sr agent %s ID", c.verb)
		}
		c.id, args = args[0], args[1:]
	default:
		return misuse("no command %q", c.verb)
	}
	switch c.verb {
	case "wait":
		flags.DurationVar(&c.patience, "for", c.patience, "")
	case "claude", "codex", "resume":
		flags.StringVar(&c.brief, "f", "", "")
		flags.DurationVar(&c.limit, "limit", 0, "")
		flags.BoolFunc("detach", "", func(string) error { c.patience = 0; return nil })
	}

	if err := flags.Parse(args); err != nil {
		return misuse("%v", err)
	}
	switch {
	case flags.NArg() > 0:
		return misuse("%q is one word too many. The brief is a file (-f) or standard input", flags.Arg(0))
	case c.spec.CLI != "" && c.spec.Model == "":
		return misuse("say which model: -m MODEL")
	case c.spec.CLI != "" && c.spec.Effort == "":
		return misuse("say how hard it should think: -e low, medium, high or xhigh. %s's own default may be its highest", c.verb)
	}
	return c, nil
}

// runAgentCommand does what the command says and returns how the run stands.
func (r srRunner) runAgentCommand(runs agentrun.Runner, c agentCommand) (agentrun.Result, error) {
	var brief []byte
	var err error
	if c.verb != "wait" && c.verb != "stop" {
		if brief, err = r.agentBrief(c.brief); err != nil {
			return agentrun.Result{}, &agentrun.Refusal{Code: agentrun.ExitUsage, Why: err.Error()}
		}
	}
	switch c.verb {
	case "claude", "codex":
		// The sandboxes compare real paths.
		if c.spec.Dir, err = filepath.Abs(c.spec.Dir); err == nil {
			c.spec.Dir, err = filepath.EvalSymlinks(c.spec.Dir)
		}
		if err == nil {
			c.id, err = runs.Start(c.spec, brief, c.limit)
		}
	case "resume":
		err = runs.Resume(c.id, brief, c.limit)
	case "stop":
		err, c.patience = runs.Stop(c.id), 30*time.Second
	}
	if err != nil {
		return agentrun.Result{}, err
	}
	return runs.Wait(c.id, c.patience)
}

// agentBrief is what to ask the agent: the file, or standard input.
func (r srRunner) agentBrief(file string) (brief []byte, err error) {
	if file != "" {
		brief, err = os.ReadFile(file)
	} else if stdinIsTerminal(r.in) {
		return nil, errors.New("no brief: name it with -f FILE, or pipe it in")
	} else {
		brief, err = io.ReadAll(r.in)
	}
	if err == nil && strings.TrimSpace(string(brief)) == "" {
		err = errors.New("the brief is empty")
	}
	return brief, err
}

func printAgentJSON(out io.Writer, value any, code int) error {
	encoder := json.NewEncoder(out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", " ")
	if err := encoder.Encode(value); err != nil || code == 0 {
		return err
	}
	return quietFailure{what: "sr agent", code: code}
}

func printAgentRuns(out io.Writer, runs agentrun.Runner) error {
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	all := runs.List()
	for _, run := range all[max(0, len(all)-20):] {
		result, err := runs.Wait(run.ID, 0)
		if err != nil {
			return err
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s %s\t%s\n", run.ID, result.Status, run.Created.Local().Format("Jan _2 15:04"), run.Model, run.Effort, run.Dir)
	}
	return table.Flush()
}

func (r srRunner) agentRunner() agentrun.Runner {
	routeHome := os.Getenv("CLAUDE_ROUTE_HOME")
	if routeHome == "" {
		home, _ := os.UserHomeDir()
		routeHome = filepath.Join(home, ".claude-route")
	}
	names := map[string]string{}
	return agentrun.Runner{
		Dir:   filepath.Join(storepath.StateDir(), "agents"),
		Shims: filepath.Join(routeHome, "bin"),
		Healthy: func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			var health struct{ OK bool }
			return daemonGet(ctx, "/_subrouter/health", &health) && health.OK
		},
		Serving: func(cli agentrun.CLI, conversation string) string {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			return r.agentAccount(ctx, cli, conversation, names)
		},
	}
}

// agentAccount is the account that serves a conversation now, by the name
// sr status shows, or "" when the daemon does not say. A Claude account's id is
// that name. A Codex one's is a hash, so its login is looked up, once: names
// keeps it.
func (r srRunner) agentAccount(ctx context.Context, cli agentrun.CLI, conversation string, names map[string]string) string {
	local := localDaemon()
	rows, _ := r.fetchServerSessionAssignments(ctx, local, string(cli), conversation)
	row, _ := assignmentForSession(rows, string(cli), conversation)
	id, on := row.AccountID, ""
	if row.ServedBy == "remote" {
		id, on = row.ServedAccount, " on "+row.ServedPeer
	}
	switch {
	case id == "":
		return ""
	case cli == agentrun.Claude:
		return id + on
	case names[id] != "":
		return names[id]
	}
	var statuses []proxy.AccountUsageStatus
	if on == "" {
		statuses, _, _ = r.fetchServerUsageStatusesAt(ctx, local, usageStatusSnapshotRoute)
	} else if peers, _, err := fetchLocalPeerView(r, ctx); err == nil {
		for _, peer := range peers {
			if peer.Name == row.ServedPeer {
				_ = json.Unmarshal(peer.Accounts, &statuses)
			}
		}
	}
	status, _ := usageStatusForAccount(statuses, accounts.ProviderCodex, id)
	names[id] = accountDisplayLabel(status, id) + on
	return names[id]
}

// runAgentStep is the hidden command that keeps an agent running after the
// command that started it has ended.
func runAgentStep(program string, args []string) error {
	return srRunner{program: program, store: accounts.DefaultCodexStore(), client: &http.Client{}, errOut: io.Discard}.agentRunner().Step(args)
}

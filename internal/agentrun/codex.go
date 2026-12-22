package agentrun

import (
	"cmp"
	"encoding/json"
	"os/exec"
	"slices"
	"strings"
)

var codex = vendor{args: codexArgs, read: readCodex, threadUsage: true}

// codexArgs puts every setting before the word resume: after it Codex refuses
// -s and -C, and silently falls back to its config for the rest. The caller's
// own words come first of all, because -i takes every word up to the next flag.
func codexArgs(s Spec, conversation string) []string {
	args := append([]string{"exec"}, s.Extra...)
	sandbox := map[Access]string{Read: "read-only", Write: "workspace-write", Full: "danger-full-access"}[s.Access]
	if s.Access == Write {
		for _, dir := range gitDirs(s.Dir) {
			args = append(args, "--add-dir", dir)
		}
	}
	args = append(args, "-m", s.Model, "-c", `model_reasoning_effort="`+s.Effort+`"`, "-c", `approval_policy="never"`,
		"-s", sandbox, "-C", s.Dir, "--skip-git-repo-check", "--json")
	if conversation != "" {
		args = append(args, "resume", conversation)
	}
	return append(args, "-") // the prompt is standard input
}

// gitDirs are the folders git writes a commit of dir to. Codex keeps them
// read-only, so without them it could edit and not commit. A worktree has two:
// its own, and the repository's.
func gitDirs(dir string) []string {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir").Output()
	if err != nil {
		return nil // not a repository
	}
	return slices.Compact(strings.Split(strings.TrimSpace(string(out)), "\n"))
}

func readCodex(line []byte, r *Result) {
	var e struct {
		Type     string
		ThreadID string `json:"thread_id"`
		Message  string // error
		Item     struct{ Type, Text string }
		Error    struct{ Message string } // turn.failed
		Usage    struct {
			Input  int64 `json:"input_tokens"`
			Cached int64 `json:"cached_input_tokens"`
			Output int64 `json:"output_tokens"`
		}
	}
	_ = json.Unmarshal(line, &e)
	switch e.Type {
	case "thread.started":
		r.Conversation = e.ThreadID
	case "error":
		r.Waiting = e.Message
	case "item.completed":
		if e.Item.Type == "agent_message" {
			r.Answer = e.Item.Text
		}
	case "turn.failed":
		r.Status, r.Error = Failed, cmp.Or(e.Error.Message, "the turn failed")
	case "turn.completed":
		r.Status = Done
		r.Usage = &Usage{Input: e.Usage.Input, Cached: e.Usage.Cached, Output: e.Usage.Output}
	}
}

package agentrun

import (
	"cmp"
	"encoding/json"
	"fmt"
	"strings"
)

var claude = vendor{args: claudeArgs, read: readClaude}

// claudeArgs gives read and write Claude Code's own Bash sandbox, which allows
// a shell command without asking and keeps it to the directory. The prompt is
// standard input.
func claudeArgs(s Spec, conversation string) []string {
	args := []string{"-p", "--output-format", "stream-json", "--verbose", "--permission-prompts", "none",
		"--model", s.Model, "--effort", s.Effort}
	sandbox := map[string]any{"enabled": true, "autoAllowBashIfSandboxed": true, "allowUnsandboxedCommands": false}
	switch s.Access {
	case Read:
		args = append(args, "--permission-mode", "default", "--disallowedTools", "Edit,Write,NotebookEdit")
		sandbox["filesystem"] = map[string]any{"denyWrite": []string{s.Dir}}
	case Write:
		args = append(args, "--permission-mode", "acceptEdits")
	case Full:
		args = append(args, "--permission-mode", "bypassPermissions")
		sandbox = nil
	}
	if sandbox != nil {
		settings, _ := json.Marshal(map[string]any{"sandbox": sandbox})
		args = append(args, "--settings", string(settings))
	}
	if conversation != "" {
		args = append(args, "--resume", conversation)
	}
	return append(args, s.Extra...)
}

func readClaude(line []byte, r *Result) {
	var e struct {
		Type, Subtype string
		SessionID     string `json:"session_id"`
		Model         string // system init

		Attempt     int // system api_retry
		ErrorStatus int `json:"error_status"`
		Error       string

		ParentToolUse string `json:"parent_tool_use_id"` // assistant: set on a subagent's message
		Message       struct {
			Model   string
			Content []struct{ Type, Text string }
		}

		IsError bool   `json:"is_error"` // result
		Result  string // the last message
		Errors  []string
		Denials []struct {
			Tool string `json:"tool_name"`
		} `json:"permission_denials"`
		Usage struct {
			Fresh      int64 `json:"input_tokens"`
			CacheWrite int64 `json:"cache_creation_input_tokens"`
			CacheRead  int64 `json:"cache_read_input_tokens"`
			Output     int64 `json:"output_tokens"`
		}
	}
	_ = json.Unmarshal(line, &e)
	r.Conversation = cmp.Or(e.SessionID, r.Conversation)
	switch {
	case e.Type == "system" && e.Subtype == "init":
		r.Model = e.Model
	case e.Type == "system" && e.Subtype == "api_retry":
		r.Waiting = fmt.Sprintf("retry %d after %s", e.Attempt, e.Error)
		if e.ErrorStatus != 0 {
			r.Waiting = fmt.Sprintf("retry %d after %d", e.Attempt, e.ErrorStatus)
		}
	case e.Type == "assistant" && e.ParentToolUse == "" && e.Message.Model != "<synthetic>": // that one is an API error
		for _, part := range e.Message.Content {
			r.Answer = cmp.Or(part.Text, r.Answer)
		}
	case e.Type == "result":
		r.Usage = &Usage{Input: e.Usage.Fresh + e.Usage.CacheWrite + e.Usage.CacheRead, Cached: e.Usage.CacheRead, Output: e.Usage.Output}
		r.Denied = nil
		for _, denial := range e.Denials {
			r.Denied = append(r.Denied, denial.Tool)
		}
		if e.IsError || e.Subtype != "success" { // an API error still has the subtype "success"
			r.Status, r.Error = Failed, cmp.Or(e.Result, strings.Join(e.Errors, "; "), e.Subtype)
		} else {
			r.Status, r.Error, r.Answer = Done, "", e.Result
		}
	}
}

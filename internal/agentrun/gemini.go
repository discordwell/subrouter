package agentrun

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/agy"
	"github.com/discordwell/subrouter/internal/storepath"
)

// gemini is Google's own program. Its login serves in it alone, so a run goes past the pool (docs/design/google.md).
var gemini = vendor{args: geminiArgs, read: readGemini, threadUsage: true,
	own: &own{program: agy.Program, ready: geminiReady, ended: geminiEnded}}

// geminiPatience is how long agy may take to say what is left, before a turn and after it.
const geminiPatience = 20 * time.Second

// geminiArgs gives read and write agy's own sandbox, in which a command runs without asking, sees Dir as far as the rules allow and has
// no network. What agy would have to ask about ends its turn with no answer, so the rules name what can be foreseen. They replace those
// of the person's settings.json, and credits that cost money stay out of it. The prompt is standard input.
func geminiArgs(s Spec, conversation string) []string {
	args := []string{"--output-format", "stream-json", "--disable-slash-commands", "--model", s.Model, "--effort", s.Effort}
	settings := map[string]any{"useG1Credits": false, "enableTerminalSandbox": false}
	if s.Access == Full {
		args = append(args, "--dangerously-skip-permissions")
	} else {
		args = append(args, "--sandbox")
		home, _ := os.UserHomeDir()
		allow := []string{"read_file(*)"}
		// The logins of the pool stay out of what is sent to Google.
		deny := []string{"mcp(*)", "read_url(*)", "execute_url(*)", "read_file(" + storepath.StateDir() + ")", "read_file(" + filepath.Join(home, ".ssh") + ")"}
		mode := ""
		if s.Access == Write {
			mode = "accept-edits"
			for _, dir := range append([]string{s.Dir}, gitDirs(s.Dir)...) {
				allow = append(allow, "write_file("+dir+")")
			}
		} else {
			deny = append(deny, "write_file(*)")
		}
		settings = map[string]any{"useG1Credits": false, "enableTerminalSandbox": true, "toolPermission": "proceed-in-sandbox", "agentMode": mode,
			"allowNonWorkspaceAccess": false, "permissions": map[string]any{"allow": allow, "deny": deny}}
	}
	body, _ := json.Marshal(settings)
	args = append(args, "--settings", string(body))
	if conversation != "" {
		args = append(args, "--conversation", conversation)
	}
	return append(args, s.Extra...)
}

func readGemini(line []byte, r *Result) {
	var e struct {
		Event        string
		Conversation string `json:"conversation_id"`
		Init         struct{ Model string }
		Step         struct {
			Conversation string `json:"conversation_id"` // a subagent has its own
			Index        int    `json:"step_index"`
			Type         string `json:"step_type"`
			Text         string `json:"text_delta"`
		} `json:"step_update"`
		Result struct {
			Conversation            string `json:"conversation_id"`
			Status, Response, Error string
			Usage                   struct {
				Fresh  int64 `json:"input_tokens"`
				Cached int64 `json:"cache_read_tokens"`
				Output int64 `json:"output_tokens"`
			}
			Denied []struct {
				Name string `json:"display_name"`
			} `json:"denied_actions"`
		}
	}
	_ = json.Unmarshal(line, &e)
	switch e.Event {
	case "init":
		r.Conversation, r.Model = e.Conversation, cmp.Or(e.Init.Model, r.Model)
	case "step_update":
		if e.Step.Type != "agent_response" || e.Step.Text == "" || e.Step.Conversation != r.Conversation {
			return
		}
		if e.Step.Index != r.step {
			r.Answer, r.step = "", e.Step.Index
		}
		r.Answer += e.Step.Text
	case "result":
		end := e.Result
		r.Conversation = cmp.Or(end.Conversation, r.Conversation)
		r.Usage = &Usage{Input: end.Usage.Fresh + end.Usage.Cached, Cached: end.Usage.Cached, Output: end.Usage.Output}
		r.Denied = nil
		for _, denied := range end.Denied {
			r.Denied = append(r.Denied, denied.Name)
		}
		answer := strings.TrimSpace(end.Response)
		switch {
		case end.Status == "SUCCESS" && answer != "":
			r.Status, r.Error, r.Answer = Done, "", answer
		case end.Status == "SUCCESS" && len(r.Denied) > 0:
			r.Status, r.Error = Failed, "agy ended the turn because --access "+string(r.Access)+" does not allow "+strings.Join(r.Denied, ", ")+
				". Resume it and say how to go on without, or start it with a wider access"
		default:
			r.Status, r.Error = Failed, cmp.Or(end.Error, end.Status)
		}
	}
}

func geminiReady(s Spec) error {
	if s.Access != Full {
		actions := []string{"command", "unsandboxed"}
		if s.Access == Write {
			actions = append(actions, "write_file")
		}
		if rule, file := agy.Loose(actions...); rule != "" {
			return &Refusal{ExitOwner, "the rule " + rule + " in " + file + " lets Gemini do more than --access " + string(s.Access) + " says, and nothing takes it back for one run",
				"take that rule out in agy, with /permissions, or start the run with --access full"}
		}
	}
	if limit, is := agy.Last().Spent(s.Model); is && !limit.BackAt.IsZero() {
		return &Refusal{ExitNoPool, geminiSpent(limit), ""} // nobody asks again before that
	}
	ctx, cancel := context.WithTimeout(context.Background(), geminiPatience)
	defer cancel()
	usage, err := agy.Ask(ctx)
	switch {
	case errors.Is(err, agy.ErrNotHere):
		return &Refusal{ExitOwner, err.Error(), "install Google's Antigravity CLI (antigravity.google/docs/install), then agy login"}
	case errors.Is(err, agy.ErrSignedOut):
		return &Refusal{ExitOwner, err.Error(), "agy login"}
	}
	if limit, is := usage.Spent(s.Model); is && err == nil { // without a new answer the old one has been looked at above
		return &Refusal{ExitNoPool, geminiSpent(limit), ""}
	}
	return nil
}

// geminiEnded reads the limits once more, for sr status too. agy tries again in silence when it meets a limit, so a turn that was cut
// short there says nothing of it.
func geminiEnded(s Spec, r *Result) {
	ctx, cancel := context.WithTimeout(context.Background(), geminiPatience)
	defer cancel()
	usage, _ := agy.Ask(ctx)
	if limit, is := usage.Spent(s.Model); is && (r.Status == Failed || r.Status == OutOfTime) {
		r.Error = geminiSpent(limit) + ". " + r.Error
	}
}

func geminiSpent(limit agy.Limit) string {
	words := "Google's " + limit.ID + " " + usedUp
	if !limit.BackAt.IsZero() {
		words += " until " + limit.BackAt.Local().Format("Mon Jan _2 15:04 MST")
	}
	return words
}

package agentrun

import (
	"cmp"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/discordwell/subrouter/internal/agy"
	"github.com/discordwell/subrouter/internal/storepath"
)

// gemini is Google's own program. Its login serves in it alone, so a run goes past the pool (docs/design/google.md).
var gemini = vendor{args: geminiArgs, read: readGemini, threadUsage: true,
	told: map[Access]string{Read: "You may change no file here" + geminiAlone, Write: "You may change files in this folder alone" + geminiAlone},
	own:  &own{program: agy.Program, ready: geminiReady, ended: geminiEnded}}

// geminiAlone: agy tells its model to run a command that the sandbox stopped once more with BypassSandbox, for a person to permit it.
const geminiAlone = ", and you have no network. Nobody can permit more: a command with BypassSandbox ends your turn before you can answer. " +
	"Do without, have your helpers do without, and say what was not possible.\n\n"

// geminiArgs gives read and write agy's own sandbox, in which a command runs without asking, sees Dir as far as the rules allow and has
// no network. What agy would have to ask about ends its turn with no answer, so the rules name what can be foreseen. They replace those
// of the person's settings.json, and credits that cost money stay out of it. The prompt is standard input.
func geminiArgs(s Spec, conversation string) []string {
	args := s.Account.Words("--output-format", "stream-json", "--disable-slash-commands", "--model", s.Model, "--effort", s.Effort)
	settings := map[string]any{"useG1Credits": false, "enableTerminalSandbox": false}
	if s.Access == Full {
		args = append(args, "--dangerously-skip-permissions")
	} else {
		args = append(args, "--sandbox")
		home, _ := os.UserHomeDir()
		allow := []string{"read_file(*)"}
		// The logins of the pool and of Google stay out of what is sent to Google.
		deny := []string{"mcp(*)", "read_url(*)", "execute_url(*)", "read_file(" + storepath.StateDir() + ")", "read_file(" + filepath.Join(home, ".ssh") + ")"}
		for _, login := range agy.LoginFiles() { // on a Mac agy's own is in the Keychain, and those of the accounts beside it are files
			deny = append(deny, "read_file("+login+")")
		}
		mode := ""
		if s.Access == Write {
			mode = "accept-edits"
			for _, dir := range append([]string{s.Dir}, gitDirs(s.Dir)...) {
				allow = append(allow, "write_file("+dir+")")
			}
		} else {
			deny = append(deny, "write_file(*)")
		}
		if s.Access == picture {
			deny = append(deny, "command(*)", "unsandboxed(*)")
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
			Tool         string `json:"tool_name"`
			Info         struct {
				Parameters struct{ CommandLine, Path string }
			} `json:"tool_info"`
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
		switch {
		case e.Step.Conversation != r.Conversation:
		case e.Step.Type == "tool" && e.Step.Index > r.step:
			r.tool = cmp.Or(e.Step.Info.Parameters.CommandLine, e.Step.Info.Parameters.Path, e.Step.Tool)
		case e.Step.Type == "agent_response" && e.Step.Text != "":
			if e.Step.Index != r.step {
				r.Answer, r.step, r.tool = "", e.Step.Index, ""
			}
			r.Answer += e.Step.Text
		}
	case "result":
		end := e.Result
		r.Conversation = cmp.Or(end.Conversation, r.Conversation)
		r.Usage = &Usage{Input: end.Usage.Fresh + end.Usage.Cached, Cached: end.Usage.Cached, Output: end.Usage.Output}
		r.Answer, r.Denied = strings.TrimSpace(r.Answer), nil
		for _, denied := range end.Denied {
			r.Denied = append(r.Denied, denied.Name)
		}
		answer := strings.TrimSpace(end.Response) // all that it said in the turn, its remarks on the way too
		switch {
		case end.Status == "SUCCESS" && len(r.Denied) > 0:
			// Whoever asked for it is not heard again. After a helper the agent itself may still have given a whole answer, or only a
			// remark such as "Waiting for it", and the stream does not say which. What it said stands in Answer.
			wanted := ", which a helper of it wanted" // the stream has no steps of a helper
			if command, _, _ := strings.Cut(r.tool, "\n"); command != "" {
				wanted = ": " + command
			}
			r.Status, r.Error = Failed, "agy ended the turn because --access "+string(r.Access)+" does not allow "+strings.Join(r.Denied, ", ")+wanted+
				". Resume it and say how to go on without, or start it with a wider access"
		case end.Status == "SUCCESS" && answer != "":
			r.Status, r.Error, r.Answer = Done, "", answer
		default:
			r.Status, r.Error = Failed, cmp.Or(end.Error, end.Status)
		}
	}
}

// picture is the access of a turn that has its tool for pictures and nothing else. What a rule denies does not end a turn, as what agy
// would have to ask for does, and no wider rule of the person's goes before it.
const picture Access = "picture"

const pictureBrief = "Make one picture with your tool for pictures, and do nothing else: run no command, use no tool for files and convert nothing. " +
	"Answer with the path of the picture alone. This is what it has to show:\n\n"

// Picture has Gemini make one and returns the file, which lies in agy's own folder. agy leads to that tool through a model only, so this
// takes its smallest. What the model says is no sign: the picture itself is.
func Picture(ctx context.Context, words string) (file string, err error) {
	s := Spec{CLI: Gemini, Model: "gemini-4-hydrogen", Effort: "low", Access: picture}
	if err := geminiPlaced(&s); err != nil {
		return "", err
	}
	defer s.Account.Chat()()
	if s.Dir, err = os.MkdirTemp("", "sr-image-"); err != nil {
		return "", err
	}
	defer os.RemoveAll(s.Dir)
	child := exec.Command(agy.Program, geminiArgs(s, "")...)
	child.Dir, child.Env, child.Stdin = s.Dir, s.Account.Env(childEnv("")), strings.NewReader(pictureBrief+words)
	r := Once(ctx, Gemini, child, func() string { return "" })
	geminiEnded(s, &r)
	if file = s.Account.Picture(r.Conversation); file != "" {
		return file, nil
	}
	return "", &Refusal{Code: max(ExitFailed, r.ExitCode()), Why: cmp.Or(r.Error, "Gemini made no picture, and said: "+r.Answer)}
}

func geminiReady(s *Spec) error {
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
	return geminiPlaced(s)
}

// geminiPlaced gives a new run its account. A conversation goes on where it lies.
func geminiPlaced(s *Spec) (err error) {
	if s.ID == "" {
		if s.Account, err = GoogleAccount(s.Model); err != nil || s.Account != "" {
			return err
		}
	}
	return googleServes(s.Account, s.Model)
}

// geminiEnded reads the limits once more, for sr status too. agy tries again in silence when it meets a limit, so a turn that was cut
// short there says nothing of it.
func geminiEnded(s Spec, r *Result) {
	if r.Status == Failed && len(r.Denied) == 0 { // else the error is ours, with a command in it
		if words := agy.Closing(r.Error); words != "" {
			_ = s.Account.Close(words)
			if why, fix := agy.Accounts().Bars(s.Account); why != "" {
				r.Error = why + ". What mends it: " + fix
			}
			return
		}
	}
	usage, _ := s.Account.Ask()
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

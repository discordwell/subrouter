//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/config"
)

// The newest Claude Code, started by `sr claude`, has to mend a script through a router that was just built. Nothing else hears of
// it when the agent asks for something new. A made-up model leads it, and the real one where SUBROUTER_TEST_CLAUDE_TOKEN holds a
// login (`claude setup-token`), which big.yml takes from the repository's secret of that name.
func TestARealAgentWorksThroughTheRouter(t *testing.T) {
	agent := os.Getenv("SUBROUTER_TEST_CLAUDE_BINARY")
	if agent == "" {
		t.Skip("SUBROUTER_TEST_CLAUDE_BINARY names no Claude Code")
	}
	program := filepath.Join(t.TempDir(), "subrouter")
	runCommand(t, "go", "build", "-o", program, ".")
	model := httptest.NewServer(http.HandlerFunc(leadsThroughTheTask))
	defer model.Close()
	for name, c := range map[string]struct{ login, upstream, way string }{ // a made-up login must never get to Anthropic
		"a made-up model": {agentclaude.SetupTokenPrefix + "-" + strings.Repeat("made-up", 8), model.URL, "http://127.0.0.1:1"},
		"the real model":  {os.Getenv("SUBROUTER_TEST_CLAUDE_TOKEN"), "https://api.anthropic.com", os.Getenv("HTTPS_PROXY")},
	} {
		t.Run(name, func(t *testing.T) {
			if c.login == "" {
				t.Skip("the secret SUBROUTER_TEST_CLAUDE_TOKEN holds no login, so no real model is asked")
			}
			home, work := openTempDir(t), t.TempDir()
			if err := (agentclaude.Store{Dir: filepath.Join(home, "state", "codex")}).ImportProfileCredential("work", agentclaude.SetupTokenCredential(c.login, time.Now())); err != nil {
				t.Fatal(err)
			}
			listenSomewhere(t, home)
			settings, _, _, _ := config.Load(filepath.Join(home, "state"))
			const check = "[ \"$(sh add.sh 2 3)\" = 5 ] && echo passed\n"
			putFile(t, filepath.Join(work, "check.sh"), check)
			putFile(t, filepath.Join(work, "add.sh"), "echo $(($1 - $2))\n")
			ctx, end := context.WithTimeout(t.Context(), 5*time.Minute)
			run := func(args ...string) *exec.Cmd {
				command := exec.CommandContext(ctx, program, args...)
				command.Dir = work
				command.Env = append(append(os.Environ(), serveChildSandbox(home)...), "PATH="+filepath.Dir(agent)+":"+os.Getenv("PATH"),
					"SUBROUTER_LOCAL_BASE_URL=http://"+settings.Listen+"/v1", "HTTPS_PROXY="+c.way, "SUBROUTER_TEST_CLAUDE_TOKEN=", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1")
				return command
			}
			log := &lockedBuffer{}
			daemon := run("serve", "--claude-upstream", c.upstream)
			daemon.Stdout, daemon.Stderr = log, log
			if err := daemon.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { end(); _ = daemon.Wait() }()
			for !serverHealthy(ctx, http.DefaultClient, "http://"+settings.Listen) && ctx.Err() == nil {
				time.Sleep(50 * time.Millisecond)
			}
			said, err := run("claude", "-p", "check.sh fails. Mend add.sh, leave check.sh as it is, and run it to see that it passes.",
				"--model", "haiku", "--max-turns", "15", "--dangerously-skip-permissions").CombinedOutput()
			result, _ := exec.Command("sh", "-c", "cd '"+work+"' && sh check.sh").CombinedOutput()
			if now, _ := os.ReadFile(filepath.Join(work, "check.sh")); err != nil || string(now) != check || string(result) != "passed\n" {
				t.Fatalf("the task is not done: %v, the check says %q. Claude Code said:\n%s\nThe router's log:\n%s", err, result, said, log)
			}
		})
	}
}

// leadsThroughTheTask answers a turn that has tools with the command that mends the script, and any other with a word.
func leadsThroughTheTask(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.URL.Path != "/v1/messages" {
		http.NotFound(w, r)
		return
	}
	block, delta, stop := `{"type":"text","text":""}`, `{"type":"text_delta","text":"done"}`, "end_turn"
	if strings.Contains(string(body), `"name":"Bash"`) && !strings.Contains(string(body), `"tool_result"`) {
		input, _ := json.Marshal(`{"command":"echo 'echo $(($1 + $2))' > add.sh; sh check.sh","description":"Mend the script"}`)
		block, delta, stop = `{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}`, `{"type":"input_json_delta","partial_json":`+string(input)+`}`, "tool_use"
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, event := range []string{`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-5","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":` + block + `}`, `{"type":"content_block_delta","index":0,"delta":` + delta + `}`, `{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"` + stop + `"},"usage":{"output_tokens":5}}`, `{"type":"message_stop"}`} {
		kind, _, _ := strings.Cut(strings.TrimPrefix(event, `{"type":"`), `"`)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, event)
	}
}

package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// sr recover finds a chat of Claude Code that ended in an error, with the output of each task that it had, once, by where Claude Code
// keeps them, and says so to the agent that goes on.
func TestRecoveryFixture(t *testing.T) {
	const id = "11111111-1111-1111-1111-111111111111"
	root := t.TempDir()
	putFile(t, filepath.Join(root, "projects/demo", id+".jsonl"), `{"cwd":"/work","message":{"content":"API Error: capacity"}}`+"\n")
	putFile(t, filepath.Join(root, "tmp/claude-501/-work", id, "tasks/task.output"), "result: failure\ncontinue")
	t.Setenv("SUBROUTER_CLAUDE_SESSION_ROOT", filepath.Join(root, "projects"))
	t.Setenv("SUBROUTER_RECOVERY_TASK_ROOTS", filepath.Join(root, "tmp"))
	var out bytes.Buffer
	if err := runRecoveryCommand([]string{"list", "--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var found []recoverySession
	if err := json.Unmarshal(out.Bytes(), &found); err != nil || len(found) != 1 || found[0].ID != id || found[0].Lifecycle != "errored" || len(found[0].Tasks) != 1 {
		t.Fatalf("%v: %s", err, &out)
	}
	if prompt := recoveryPrompt(found[0], "task"); !strings.Contains(prompt, "API Error") || !strings.Contains(prompt, "task.output") {
		t.Error(prompt)
	}
}

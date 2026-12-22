package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/agentrun"
	"github.com/discordwell/subrouter/internal/proxy"
)

func TestSRAgentCommandLine(t *testing.T) {
	for _, test := range []struct {
		line string
		want agentCommand
	}{
		{"codex -m big -e high -f brief.md", agentCommand{
			verb: "codex", brief: "brief.md", patience: 9 * time.Minute,
			spec: agentrun.Spec{CLI: agentrun.Codex, Model: "big", Effort: "high", Access: agentrun.Read, Dir: "."},
		}},
		{"claude -m opus -e low -C ../tree --access write --limit 20m --detach -- -i mock.png -- x", agentCommand{
			verb: "claude", limit: 20 * time.Minute,
			spec: agentrun.Spec{CLI: agentrun.Claude, Model: "opus", Effort: "low", Access: agentrun.Write, Dir: "../tree",
				Extra: []string{"-i", "mock.png", "--", "x"}},
		}},
		{"resume codex-1 -f next.md --limit 90s", agentCommand{verb: "resume", id: "codex-1", brief: "next.md", limit: 90 * time.Second, patience: 9 * time.Minute}},
		{"wait codex-1 --for 5s", agentCommand{verb: "wait", id: "codex-1", patience: 5 * time.Second}},
		{"stop codex-1", agentCommand{verb: "stop", id: "codex-1", patience: 9 * time.Minute}},
	} {
		got, err := parseAgentCommand(strings.Fields(test.line))
		if err != nil || !reflect.DeepEqual(got, test.want) {
			t.Errorf("sr agent %s:\n got %+v (%v)\nwant %+v", test.line, got, err, test.want)
		}
	}
}

// srAgent runs sr agent as main does, and returns what it prints and its exit
// code. The daemon answers with handler, or is down when that is nil.
func srAgent(t *testing.T, handler http.HandlerFunc, stdin io.Reader, args ...string) (map[string]string, int) {
	t.Helper()
	home := sandboxHostConfig(t)
	t.Setenv("CLAUDE_ROUTE_HOME", filepath.Join(home, "route"))
	for _, name := range []string{"SR_AGENT_PARENT", "CODEX_SANDBOX", "SANDBOX_RUNTIME"} {
		t.Setenv(name, "")
	}
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "http://127.0.0.1:9")
	if handler != nil {
		serveLocalPeerView(t, handler)
	}
	shims := filepath.Join(home, "route", "bin")
	if err := os.MkdirAll(shims, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shims, "codex"), []byte("# knows pool-only\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	runner := srRunner{program: "sr", in: stdin, out: &out, errOut: &errOut, client: &http.Client{}}
	code := 0
	if err := runner.run(t.Context(), append([]string{"agent"}, args...)); err != nil {
		code = commandExit(&errOut, "subrouter", err)
	}
	if errOut.Len() > 0 {
		t.Errorf("sr agent %v wrote on standard error: %s", args, errOut.String())
	}
	var printed map[string]string
	if err := json.Unmarshal(out.Bytes(), &printed); err != nil {
		t.Fatalf("sr agent %v did not print one JSON object of words: %v\n%s", args, err, out.String())
	}
	return printed, code
}

func TestSRAgentSaysWhyNothingWasStarted(t *testing.T) {
	for _, test := range []struct {
		line, brief string
		code        int
		why, fix    string
	}{
		{line: "codex -e low", brief: "hi", code: 2, why: "say which model"},
		{line: "codex -m small", brief: "hi", code: 2, why: "say how hard it should think"},
		{line: "codex -m small -e low", brief: " \n", code: 2, why: "the brief is empty"},
		{line: "codex -m small -e low hi", code: 2, why: `"hi" is one word too many`},
		{line: "codex -m small -e low --access all", code: 2, why: "read, write or full"},
		{line: "gemini -m small", code: 2, why: `no command "gemini"`},
		{line: "wait", code: 2, why: "which run?"},
		{line: "wait codex-1", code: 2, why: `no run "codex-1" here`},
		{line: "stop ../codex", code: 2, why: `no run "../codex" here`},
		{line: "claude -m small -e low", brief: "hi", code: 4, why: "nothing would hold claude to the pool", fix: "claude-route install"},
		{line: "codex -m small -e low", brief: "hi", code: 75, why: "never falls back to your own login"},
	} {
		t.Run(test.line, func(t *testing.T) {
			printed, code := srAgent(t, nil, strings.NewReader(test.brief), strings.Fields(test.line)...)
			if code != test.code || printed["status"] != "not_started" || !strings.Contains(printed["error"], test.why) || printed["fix"] != test.fix {
				t.Errorf("exit code %d, printed %q", code, printed)
			}
		})
	}
}

// The result names an account as sr status does, wherever it is served.
func TestSRAgentNamesTheServingAccount(t *testing.T) {
	session := map[string]any{"session_id": "s1", "updated_at": "2026-01-01T00:00:00Z"}
	codexRow := []map[string]any{{"id": "codex-owner-0123", "provider": "codex", "auth_mode": "oauth", "label": "work@example.com"}}
	peerRows, err := json.Marshal(codexRow)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		cli     agentrun.CLI
		serving map[string]any
		want    string
	}{
		{"a Claude profile here", agentrun.Claude, map[string]any{"account_id": "work", "served_by": "local"}, "work"},
		{"a Claude profile on a peer", agentrun.Claude, map[string]any{"account_id": "here", "served_by": "remote", "served_account": "work", "served_peer": "box"}, "work on box"},
		{"a Codex login here", agentrun.Codex, map[string]any{"account_id": "codex-owner-0123", "served_by": "local"}, "work@example.com"},
		{"a Codex login on a peer", agentrun.Codex, map[string]any{"served_by": "remote", "served_account": "codex-owner-0123", "served_peer": "box"}, "work@example.com on box"},
		{"a session the daemon does not know", agentrun.Codex, map[string]any{"session_id": "other"}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			sandboxHostConfig(t)
			row := map[string]any{"agent_type": string(test.cli)}
			for _, fields := range []map[string]any{session, test.serving} {
				for name, value := range fields {
					row[name] = value
				}
			}
			serveLocalPeerView(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("%s %s: sr agent only reads the daemon", r.Method, r.URL.Path)
				}
				answers := map[string]any{
					"/_subrouter/sessions":     []any{row},
					"/_subrouter/usage-status": codexRow,
					proxy.PeersUsageStatusPath: proxy.PeersUsageStatus{Peers: []proxy.PeerUsageView{{Name: "box", Accounts: peerRows}}},
				}
				_ = json.NewEncoder(w).Encode(answers[r.URL.Path])
			})
			runs := srRunner{client: &http.Client{}, errOut: io.Discard}.agentRunner()
			if got := runs.Serving(test.cli, "s1"); got != test.want {
				t.Errorf("served by %q, want %q", got, test.want)
			}
		})
	}
}

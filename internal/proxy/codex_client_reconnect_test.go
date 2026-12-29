package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/gorilla/websocket"
)

// The real Codex comes back by itself when its account's workspace is spent, and has its answer from the next account. The
// nightly run plays this with the newest Codex (big.yml), and docs/codex.md says how to do so by hand. The provider is
// made up, and so are the key and the home.
func TestCodexClientRecoversRetryableQuotaClose(t *testing.T) {
	binary := os.Getenv("SUBROUTER_TEST_CODEX_BINARY")
	if binary == "" {
		t.Skip("set SUBROUTER_TEST_CODEX_BINARY for native client compatibility check")
	}
	upgrader := websocket.Upgrader{}
	asked := make(chan string, 100)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		account := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		asked <- account
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		says := []string{`{"type":"error","error":{"message":"You hit your spend cap set by the owner of your workspace. Ask an owner to increase your spend cap to continue."}}`}
		if account != "token" {
			says = []string{
				`{"type":"response.created","response":{"id":"r"}}`,
				`{"type":"response.output_item.done","item":{"type":"message","role":"assistant","id":"m","content":[{"type":"output_text","text":"QUOTA_FAILOVER_OK"}]}}`,
				`{"type":"response.completed","response":{"id":"r","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
			}
		}
		for _, event := range says {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(event))
		}
		_, _, _ = conn.ReadMessage()
	}))
	defer provider.Close()
	server := shutdownDrainTestServer(t, mustURL(t, provider.URL), NewLifecycle())
	server.MaxBodyBytes = 1 << 20
	server.Accounts = append(server.Accounts, accounts.Account{ID: "b@example.com", AuthMode: accounts.AuthModeOAuth, Token: "another-token"})
	daemon := newProxyTestServer(t, server.Handler())

	home, err := os.MkdirTemp("", "codex-home-") // not of the test, since a git that Codex started may still write there when it has ended
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	config := `model_provider = "stub"
model = "gpt-5.6-sol"
[model_providers.stub]
name = "stub"
base_url = "` + daemon.URL + `/v1"
wire_api = "responses"
env_key = "SUBROUTER_STUB_KEY"
supports_websockets = true
`
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	codex := exec.CommandContext(ctx, binary, "exec", "--skip-git-repo-check", "--ephemeral", "--json", "Reply OK")
	codex.Dir = home
	codex.Env = append(slices.DeleteFunc(os.Environ(), func(set string) bool {
		return strings.HasPrefix(set, "OPENAI_") || strings.HasPrefix(set, "CODEX_")
	}), "HOME="+home, "CODEX_HOME="+home, "SUBROUTER_STUB_KEY=made-up")
	said, err := codex.CombinedOutput()
	if err != nil || !strings.Contains(string(said), "QUOTA_FAILOVER_OK") || len(asked) < 2 || <-asked != "token" {
		t.Fatalf("Codex did not come back: %v\n%s", err, said)
	}
}

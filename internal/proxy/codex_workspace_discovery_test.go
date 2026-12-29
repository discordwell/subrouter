package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// Before it answers account/read, Codex (since 0.162) asks which workspaces there are, and stops unless the one of its own
// login is there exactly once, with an https origin and a routing that it knows (workspace_routing.rs of its app-server).
// ChatGPT would list those of the pool's account, so the daemon answers. Without one workspace it has nothing to say.
func TestCodexWorkspaceDiscoveryIncludesTheSelectedWorkspace(t *testing.T) {
	var asked atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		_, _ = w.Write([]byte(`{"accounts":[{"id":"of the pool"}]}`))
	}))
	defer provider.Close()
	daemon := pluginTestServer(t, provider)
	for _, row := range []struct {
		path, workspace string
		forwarded       bool
	}{
		{"/backend-api/wham/accounts/check", "a1b2c3d4-0000-4000-8000-selected0001", false},
		{"/backend-api/api/codex/accounts/check", "a1b2c3d4-0000-4000-8000-selected0001", false},
		{"/backend-api/wham/accounts/check", "", true},
		{"/backend-api/wham/accounts/check", `x"},{"id":"y`, true},
	} {
		request := requestFromHere(http.MethodGet, row.path, nil)
		if row.workspace != "" {
			request.Header.Set("ChatGPT-Account-Id", row.workspace)
		}
		answer, before := httptest.NewRecorder(), asked.Load()
		daemon.ServeHTTP(answer, request)
		var is struct {
			Accounts []struct {
				ID      string `json:"id"`
				Origin  string `json:"workspace_backend_origin"`
				Routing string `json:"account_routing_override"`
			} `json:"accounts"`
		}
		_ = json.Unmarshal(answer.Body.Bytes(), &is)
		own := len(is.Accounts) == 1 && is.Accounts[0].ID == row.workspace && strings.HasPrefix(is.Accounts[0].Origin, "https://") && is.Accounts[0].Routing == "NO_CONSTRAINT"
		if forwarded := asked.Load() > before; forwarded != row.forwarded || own == row.forwarded {
			t.Errorf("%+v: ChatGPT was asked: %v; the answer is %d %s", row, forwarded, answer.Code, answer.Body)
		}
	}
}

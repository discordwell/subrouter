package proxy

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// A newer sr sends a login with a field that this server does not know. The refusal names the field, so that whoever reads it sees
// that the two are of different versions, and says nothing of what was in it.
func TestAccountImportNamesUnknownFieldInRejection(t *testing.T) {
	ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, nil, nil)
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	login, err := json.Marshal(proxyStoredOAuthAccount("owner@example.com", "fresh", time.Now().Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	newer := `{"provider":"codex","codex":{"futureField":"from-a-newer-client",` + strings.TrimPrefix(string(login), "{") + `}`
	w := serveProtectedAccountImport(Server{AccountRef: ref, AdminToken: "secret"}.Handler(), []byte(newer))
	if said := w.Body.String(); w.Code != http.StatusBadRequest || !strings.Contains(said, `"futureField"`) || strings.Contains(said, "from-a-newer-client") || len(ref.All()) != 0 {
		t.Errorf("answered %d %s, and %d accounts are here", w.Code, said, len(ref.All()))
	}
}

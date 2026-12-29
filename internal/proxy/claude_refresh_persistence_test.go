package proxy

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// A refresh token is good once. One that the provider refused is never sent again: not after a restart, not by the worker that
// takes over during an update, and not after an update from a build that kept its marks in files of their own. A new sign-in is
// asked with at once, and no token is written down.
func TestDeadClaudeRefreshChainSurvivesDaemonRestart(t *testing.T) {
	account := accounts.Account{ID: "account-a", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "sensitive-access-token", CredentialVersion: "sensitive-refresh-version"}
	repaired := account
	repaired.Token, repaired.CredentialVersion = "repaired-access", "repaired-refresh"
	for name, mark := range map[string]func(t *testing.T, dir string, daemon func() *AccountRef){
		"by this build": func(t *testing.T, dir string, daemon func() *AccountRef) {
			daemon().noteCredResult(account, errors.New("Claude OAuth refresh failed: 400 Bad Request: invalid_grant"))
			body, err := os.ReadFile(filepath.Join(dir, accounts.ClaudeCostStateFile))
			if err != nil || strings.Contains(string(body), "sensitive") {
				t.Fatalf("on disk is %q, %v", body, err)
			}
		},
		"by a build from before 2026-12-29": func(t *testing.T, dir string, _ func() *AccountRef) {
			// The name is what 40426984 gave this login.
			mark := filepath.Join(dir, "terminal-refresh", "efd3163fe6f0f8f5c53e98594654ae5027b6b62915bef9861c273904db47da95.status")
			if err := errors.Join(os.MkdirAll(filepath.Dir(mark), 0o700), os.WriteFile(mark, []byte("invalid_grant\n"), 0o600)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			daemon := func() *AccountRef {
				return &AccountRef{store: accounts.CodexStore{Dir: dir}, claudeStore: agentclaude.Store{Dir: dir}}
			}
			other := account
			other.ID = "account-b"
			daemon().noteCredResult(other, errors.New("invalid_grant")) // so that there is a list, which is read
			beside := daemon()
			if _, refused := beside.terminalCredFailure(account); refused {
				t.Fatal("refused before anybody refused it")
			}
			mark(t, dir, daemon)
			for who, ref := range map[string]*AccountRef{"the worker beside it": beside, "the next one": daemon()} {
				if _, err := ref.Refresh(t.Context(), account); err == nil || !strings.Contains(err.Error(), "invalid_grant") {
					t.Errorf("%s would send the token again: %v", who, err)
				}
				ref.noteCredResult(account, errors.New("invalid_grant")) // from work that began before the sign-in
				if _, refused := ref.terminalCredFailure(repaired); refused {
					t.Errorf("%s holds a new sign-in for refused", who)
				}
			}
		})
	}
}

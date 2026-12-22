package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	accountpkg "github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/fsutil"
)

// A provider-rejected single-use refresh chain cannot recover by repeating
// the same request. Keep this tiny negative marker across Mac-mini worker
// restarts. Each credential gets a separate atomic file so concurrent workers
// never overwrite other accounts' failures. No token or upstream body is saved.
func (r *AccountRef) claudeTerminalRefreshMarkerPath(account accounts.Account) string {
	if r == nil || account.Provider != accounts.ProviderClaude || r.claudeStore.Dir == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(credFailureKey(account)))
	return filepath.Join(r.claudeStore.Dir, "terminal-refresh", hex.EncodeToString(digest[:])+".status")
}

func (r *AccountRef) persistedClaudeTerminalFailure(account accounts.Account) (error, bool) {
	path := r.claudeTerminalRefreshMarkerPath(account)
	if path == "" {
		return nil, false
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	switch reason := strings.TrimSpace(string(body)); reason {
	case "invalid_grant", "refresh_token_reused":
		return errors.New(reason), true
	default:
		return nil, false
	}
}

func (r *AccountRef) persistClaudeTerminalFailure(account accounts.Account, err error) {
	if err == nil || !irreparableClaudeRefreshFailure(err) {
		return
	}
	path := r.claudeTerminalRefreshMarkerPath(account)
	if path == "" {
		return
	}
	reason := "invalid_grant"
	if strings.Contains(strings.ToLower(err.Error()), "refresh_token_reused") {
		reason = "refresh_token_reused"
	}
	if mkdirErr := os.MkdirAll(filepath.Dir(path), 0o700); mkdirErr != nil {
		slog.Warn("cannot persist terminal Claude credential state", "error", mkdirErr)
		return
	}
	if writeErr := fsutil.WriteFileAtomic(path, []byte(reason+"\n"), 0o600); writeErr != nil {
		slog.Warn("cannot persist terminal Claude credential state", "error", writeErr)
	}
}

// ClaudeLoginRefused is how the provider refused the login that a Claude
// profile on this machine holds, "" when no refusal is on record. It asks
// nobody: it goes by what the daemon here wrote down.
func ClaudeLoginRefused(store accounts.CodexStore, claudeStore agentclaude.Store, name string, login *agentclaude.CredentialInfo) string {
	if login == nil || login.AccessToken == "" {
		return "it has no tokens, which is how Claude Code leaves a login that was refused"
	}
	ref := &AccountRef{store: store, claudeStore: claudeStore}
	account := accounts.Account{
		ID: name, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: login.AccessToken,
		CredentialVersion: accountpkg.OAuthCredentialVersion(login.AccessToken, login.RefreshToken),
	}
	if reason, refused := ref.persistedClaudeTerminalFailure(account); refused {
		return reason.Error()
	}
	if _, revoked := claudeCredentialRevokedSince(ref.claudeCostStore(), account); revoked {
		return "revoked"
	}
	return ""
}

// LoginEnded reports whether a usage-status row's error says that only a new
// sign-in brings the login back. An account on hold and a renewal that got no
// verdict are none.
func LoginEnded(rowError string) bool {
	err := errors.New(rowError)
	return !accountOnHold(err) && !refreshFailureIsTransient(context.Background(), err) && refreshFailureCannotServe(err)
}

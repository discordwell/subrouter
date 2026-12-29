package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"

	accountpkg "github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// olderClaudeMark is how a build from before 2026-12-29 wrote down that the refresh token of a Claude login was refused, in a file
// for each. Nothing writes one any more. It goes when no machine has such a build to come from.
func (r *AccountRef) olderClaudeMark(account accounts.Account) (words string, marked bool) {
	if account.Provider != accounts.ProviderClaude || r.claudeStore.Dir == "" {
		return "", false
	}
	login := sha256.Sum256([]byte(account.CredentialIdentity()))
	name := sha256.Sum256([]byte(string(account.Provider) + "\x00" + account.ID + "\x00" + string(login[:])))
	body, err := os.ReadFile(filepath.Join(r.claudeStore.Dir, "terminal-refresh", hex.EncodeToString(name[:])+".status"))
	words = strings.TrimSpace(string(body))
	return words, err == nil && (words == "invalid_grant" || words == "refresh_token_reused")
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
	refusal, refused := ref.logins().of(account)
	switch {
	case !refused:
		return ""
	case refusal.Kind == loginNotRenewed:
		return refusal.ErrorMessage
	}
	return "revoked"
}

// LoginEnded reports whether a usage-status row's error says that only a new
// sign-in brings the login back. An account on hold and a renewal that got no
// verdict are none.
func LoginEnded(rowError string) bool {
	err := errors.New(rowError)
	return !accountOnHold(err) && !refreshFailureIsTransient(context.Background(), err) && refreshFailureCannotServe(err)
}

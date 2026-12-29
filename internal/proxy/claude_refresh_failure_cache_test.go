package proxy

import (
	"errors"
	"testing"

	accountpkg "github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/accounts"
)

// Claude Code, or `sr claude`, signs somebody in beside the daemon, which goes on holding the login that Anthropic has refused.
// Before it says so once more it looks into the store: with a new login there the account serves at once, and Anthropic is not
// asked. With the refused one there it is not asked either, since a refresh token is good once (PATCHES §34.5).
func TestClaudeRefreshReadsTheStoreBeforeTrustingADeadVerdict(t *testing.T) {
	refused := errors.New("Claude OAuth refresh failed: 400 Bad Request: invalid_grant")
	for _, alsoTheNew := range []bool{false, true} {
		anthropic := &usageRoundTripper{}
		ref := cacheTestAccountRef(t, anthropic) // whose store holds a login of an hour, "tok" and "ref"
		held := accounts.Account{ID: "claude@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth,
			Token: "old-access", CredentialVersion: accountpkg.OAuthCredentialVersion("old-access", "old-refresh")}
		ref.accounts = []accounts.Account{held}
		ref.noteCredResult(held, refused)
		if alsoTheNew {
			stored := held
			stored.Token, stored.CredentialVersion = "tok", accountpkg.OAuthCredentialVersion("tok", "ref")
			ref.noteCredResult(stored, refused)
		}
		got, err := ref.Refresh(t.Context(), held)
		if serves := err == nil && got.Token == "tok" && ref.credentialSnapshot(accounts.ProviderClaude, held.ID).Token == "tok"; serves == alsoTheNew || anthropic.calls != 0 {
			t.Errorf("the login in the store is refused too: %v. It is %q, %v, and Anthropic was asked %d times", alsoTheNew, got.Token, err, anthropic.calls)
		}
	}
}

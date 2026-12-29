package proxy

import (
	"context"
	"time"

	accountpkg "github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// claudeRefreshCandidate is the login that a Claude renewal may go on with, or why its refresh token is not to be sent again.
// The one in memory changes only on a reload, a usage sweep or a restart, but the one in the store whenever another process
// renews it or signs in (PATCHES §34.5). So the store is read before a refusal is believed. Nothing is sent for that.
func (r *AccountRef) claudeRefreshCandidate(ctx context.Context, account accounts.Account) (accounts.Account, error) {
	if current := r.credentialSnapshot(account.Provider, account.ID); current.Token != "" {
		account = current
	}
	reason, refused := r.terminalCredFailure(account)
	if !refused {
		return account, nil
	}
	if stored, ok := r.storedClaudeCredential(ctx, account); ok {
		if _, refused := r.terminalCredFailure(stored); !refused {
			return stored, nil
		}
	}
	return account, reason
}

// storedClaudeCredential is the credential a Claude profile's store holds now,
// as account with that credential, when its identity differs from account's.
// ok is false when the store holds the same identity, cannot be read, or
// account is no Claude OAuth profile. It sends nothing to the provider.
func (r *AccountRef) storedClaudeCredential(ctx context.Context, account accounts.Account) (accounts.Account, bool) {
	if r == nil || account.Provider != accounts.ProviderClaude || account.AuthMode != accounts.AuthModeOAuth {
		return accounts.Account{}, false
	}
	profile, ok := r.claudeStore.FindProfile(account.ID)
	if !ok {
		return accounts.Account{}, false
	}
	credential, err := r.claudeStore.ProfileCredential(ctx, profile, account.CredentialVersion)
	if err != nil || credential == nil || credential.AccessToken == "" {
		return accounts.Account{}, false
	}
	stored := account
	stored.Token = credential.AccessToken
	stored.CredentialVersion = accountpkg.OAuthCredentialVersion(credential.AccessToken, credential.RefreshToken)
	// An account read without a credential version is identified by its
	// access token alone: the same token in the store is the same credential.
	if stored.CredentialIdentity() == account.CredentialIdentity() ||
		(account.CredentialVersion == "" && stored.Token == account.Token) {
		return accounts.Account{}, false
	}
	return stored, true
}

// goesOnServing reports a login whose access token says that it is good for longer than any renewal is early. It serves until
// then, whatever became of its refresh token.
func goesOnServing(account accounts.Account) bool {
	ends, known := accounts.JWTExpiryMillis(account.Token)
	return known && time.Until(time.UnixMilli(ends)) > 10*time.Minute
}

// storedCodexLogin is the login that a Codex record holds, whether it can serve or not.
func storedCodexLogin(stored accounts.StoredCodexAccount) accounts.Account {
	login := accounts.Account{ID: stored.Email, Provider: stored.ProviderOrDefault(), AuthMode: accounts.AuthModeOAuth}
	if tokens := stored.Auth.Tokens; tokens != nil {
		login.Token, login.CredentialVersion = tokens.AccessToken, accountpkg.OAuthCredentialVersion(tokens.AccessToken, tokens.RefreshToken)
	}
	return login
}

// claudeLogin is the login that the store of a Claude profile holds, credential nil where it holds or says none.
func (r *AccountRef) claudeLogin(ctx context.Context, profile agentclaude.Profile) (login accounts.Account, credential *agentclaude.CredentialInfo) {
	login = accounts.Account{ID: profile.Name, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth}
	credential, err := r.claudeStore.ProfileCredential(ctx, profile, "")
	if err != nil || credential == nil {
		return login, nil
	}
	login.Token, login.CredentialVersion = credential.AccessToken, accountpkg.OAuthCredentialVersion(credential.AccessToken, credential.RefreshToken)
	return login, credential
}

// claudeRefusalStoreRead bounds adoptReplacedClaudeCredential's read, which
// runs on the response path with no request clock of its own.
const claudeRefusalStoreRead = 5 * time.Second

// adoptReplacedClaudeCredential takes the login of a Claude profile from its
// store when that is another than account's, and reports so. Most often Claude
// Code on the same profile has renewed it, which ends the old access token at
// once: the next turn goes out on the new one, with no renewal of its own
// (PATCHES §129). No provider request is made.
func (r *AccountRef) adoptReplacedClaudeCredential(account accounts.Account) bool {
	ctx, cancel := context.WithTimeout(context.Background(), claudeRefusalStoreRead)
	defer cancel()
	stored, ok := r.storedClaudeCredential(ctx, account)
	if ok {
		r.replace(stored)
	}
	return ok
}

// renew is the renewal itself (Refresh).
func (r *AccountRef) renew(ctx context.Context, account accounts.Account) (accounts.Account, error) {
	if account.Provider == accounts.ProviderClaude {
		var candidateErr error
		account, candidateErr = r.claudeRefreshCandidate(ctx, account)
		if candidateErr != nil {
			return account, candidateErr
		}
		profile, err := r.claudeStore.Profile(account.ID)
		if err != nil {
			r.noteCredResult(account, err)
			return account, err
		}
		refreshed, presented, _, err := r.claudeStore.RefreshCredentialDetailsIfExpired(ctx, r.client, profile)
		if agentclaude.RefreshTokenRefused(err) && presented != nil && presented.AccessToken != "" {
			// What was refused is what the store held under the lock of the
			// renewal. Another process may have put it there since account was
			// read. A failure after the exchange comes with a login that lives.
			account.Token = presented.AccessToken
			account.CredentialVersion = accountpkg.OAuthCredentialVersion(presented.AccessToken, presented.RefreshToken)
		}
		r.noteCredResult(account, err)
		if err != nil {
			return account, err
		}
		r.replace(refreshed)
		return refreshed, nil
	}
	if reason, refused := r.terminalCredFailure(account); refused && refusedByProvider(reason) && !goesOnServing(account) {
		return account, reason
	}
	for _, source := range r.oauthSources {
		if source.Provider() != account.Provider {
			continue
		}
		refreshed, err := source.RefreshAccount(ctx, r.asks(source.Provider(), r.client), account)
		r.noteCredResult(account, err)
		if err != nil {
			return account, err
		}
		r.replace(refreshed)
		return refreshed, nil
	}
	if account.Provider != "" && account.Provider != accounts.ProviderCodex {
		return account, nil
	}
	if accounts.CodexRefreshReason(ctx) == "" {
		ctx = accounts.WithCodexRefreshReason(ctx, "proxy.account-refresh")
	}

	stored, ok, err := r.store.FindStoredKey(account.ID)
	var refreshed accounts.StoredCodexAccount
	if err == nil && ok {
		refreshed, _, err = r.store.RefreshStoredIfExpired(ctx, r.client, stored)
	}
	r.noteCredResult(account, err)
	if err != nil || !ok {
		return account, err
	}
	next, ok := refreshed.Account(refreshed.SourcePath(r.store))
	if !ok {
		return account, nil
	}
	r.replace(next)
	return next, nil
}

func (s Server) refreshAccount(ctx context.Context, account accounts.Account) (accounts.Account, error) {
	if s.RefreshAccountFn != nil {
		refreshed, err := s.RefreshAccountFn(ctx, account)
		if refusal, verdict := loginRefusalOf(err); verdict && ctx.Err() == nil {
			s.refuseLogin(account, refusal)
		}
		return refreshed, err
	}
	if s.AccountRef == nil {
		return account, nil
	}
	defer progressOf(ctx).errand()()
	return s.AccountRef.refreshIn(ctx, s.Lifecycle, account)
}

// renewedUnder is this machine's account id with the login it has now, when
// that is another than the one a turn was just refused on. A renewal under way
// is waited for. Nothing is renewed that is not due.
func (s Server) renewedUnder(ctx context.Context, provider accounts.Provider, id, refused string) (accounts.Account, bool) {
	account, own := s.autoResetOwnAccount(provider, id)
	if !own || refused == "" {
		return accounts.Account{}, false
	}
	account, err := s.refreshAccount(ctx, account)
	return account, err == nil && account.CredentialIdentity() != refused
}

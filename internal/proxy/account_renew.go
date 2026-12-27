package proxy

import (
	"context"
	"time"

	accountpkg "github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// claudeRefreshCandidate skips a previously rejected credential, but accepts
// a newer in-memory version of the same profile even if the in-flight request
// still carries the older account snapshot.
// claudeRefreshCandidate is the account a Claude refresh may go on with, or
// the cached terminal verdict that stops it before any provider request
// (upstream #537: a dead grant is never presented again).
//
// The verdict is keyed by credential identity. The identity this daemon holds
// in memory changes only on a reload, a usage-status sweep or a restart, but
// the profile's store changes whenever another process rotates or re-logs it
// (PATCHES §34.2, §34.5: Claude Code rotating its own item, an in-place `sr
// claude addr`, an overlapping worker), and before #537 the next refresh read
// the store and picked that up. So when every identity in memory is dead, the
// store is read too (storedClaudeCredential, no provider request): a different
// identity there that is not itself dead goes on to the refresh, which reads
// the store again under its lock; the same dead identity keeps the verdict.
func (r *AccountRef) claudeRefreshCandidate(ctx context.Context, account accounts.Account) (accounts.Account, error) {
	reason, knownDead := r.terminalCredFailure(account)
	if !knownDead {
		return account, nil
	}
	current := r.credentialSnapshot(account.Provider, account.ID)
	if current.Token != "" && current.CredentialIdentity() != account.CredentialIdentity() {
		currentReason, dead := r.terminalCredFailure(current)
		if !dead {
			return current, nil
		}
		account, reason = current, currentReason
	}
	if stored, ok := r.storedClaudeCredential(ctx, account); ok {
		if _, dead := r.terminalCredFailure(stored); !dead {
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

// claudeRefusalStoreRead bounds adoptReplacedClaudeCredential's read, which
// runs on the response path with no request clock of its own.
const claudeRefusalStoreRead = 5 * time.Second

// adoptReplacedClaudeCredential reads the store of a Claude profile whose
// in-memory credential the provider just refused. A different credential
// there, not itself known dead, is one another process wrote since: most
// often Claude Code on the same profile rotating the chain, which ends the old
// access token at once. It replaces the refused one in memory, so the refusal
// marks nothing still served and the next turn goes out on the new token with
// no refresh of its own (PATCHES §129). Marked instead, the account sat out
// the hour-long credential mark with a live login in its store. No provider
// request is made.
func (r *AccountRef) adoptReplacedClaudeCredential(refused accounts.Account) bool {
	if r == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), claudeRefusalStoreRead)
	defer cancel()
	stored, ok := r.storedClaudeCredential(ctx, refused)
	if !ok {
		return false
	}
	if _, dead := r.terminalCredFailure(stored); dead {
		return false
	}
	r.replace(stored)
	return true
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
		r.noteCredResult(account, err)
		if err != nil {
			// The exchange presented whatever the store held under the
			// refresh lock, which another process may have changed since
			// this account was read: a refusal of that grant also goes to
			// its identity, so claudeRefreshCandidate's store read finds it
			// dead and does not present it again. Only the provider's own
			// refusal (invalid_grant, refresh_token_reused) speaks for the
			// presented grant; a failure after the exchange (the persist)
			// may come with the rotated credential, which is alive.
			if agentclaude.RefreshTokenRefused(err) && presented != nil && presented.AccessToken != "" {
				read := account
				read.Token = presented.AccessToken
				read.CredentialVersion = accountpkg.OAuthCredentialVersion(presented.AccessToken, presented.RefreshToken)
				if read.CredentialIdentity() != account.CredentialIdentity() {
					r.noteCredResult(read, err)
				}
			}
			return account, err
		}
		r.replace(refreshed)
		return refreshed, nil
	}
	for _, source := range r.oauthSources {
		if source.Provider() != account.Provider {
			continue
		}
		refreshed, err := source.RefreshAccount(ctx, r.client, account)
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
		if err != nil && ctx.Err() == nil {
			s.hearLogin(account, err, time.Time{})
		}
		return refreshed, err
	}
	if s.AccountRef == nil {
		return account, nil
	}
	refreshed, err := s.AccountRef.refreshIn(ctx, s.Lifecycle, account)
	if err == nil && s.SchedulerRef != nil {
		loaded, generation, credentialRevision := s.AccountRef.CredentialSnapshot()
		s.SchedulerRef.SyncAccountCredentials(generation, credentialRevision, SchedulerAccounts(loaded))
	}
	return refreshed, err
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

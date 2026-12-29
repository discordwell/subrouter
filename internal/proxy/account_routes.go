package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

func (s Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	type safeAccount struct {
		ID       string            `json:"id"`
		Provider accounts.Provider `json:"provider"`
		AuthMode accounts.AuthMode `json:"auth_mode"`
		Label    string            `json:"label,omitempty"`
		Email    string            `json:"email,omitempty"`
		Source   string            `json:"source"`
		// MovingTo is set on a Claude profile a move marked and has not yet
		// removed: held here, served and refreshed nowhere here (§123).
		MovingTo string `json:"moving_to,omitempty"`
	}
	availableAccounts := s.accountListContext(r.Context())
	out := make([]safeAccount, 0, len(availableAccounts))
	for _, account := range availableAccounts {
		out = append(out, safeAccount{
			ID:       account.ID,
			Provider: account.Provider,
			AuthMode: account.AuthMode,
			Label:    account.Label,
			Email:    account.Email,
			Source:   account.Source,
		})
	}
	if s.AccountRef != nil {
		for _, profile := range s.AccountRef.claudeStore.ListProfiles() {
			if profile.MovingTo == "" {
				continue
			}
			out = append(out, safeAccount{
				ID:       profile.Name,
				Provider: accounts.ProviderClaude,
				AuthMode: accounts.AuthModeOAuth,
				Label:    profile.Name,
				Source:   s.AccountRef.claudeStore.ClaudeConfigDir(profile.Name),
				MovingTo: profile.MovingTo,
			})
		}
	}
	writeJSON(w, out)
}

// mayReloadAccounts: this machine alone, and a tenant for his own accounts. Among tenants nobody counts as here (mayBeRelayed), so
// there it is for whoever may drain.
func (s Server) mayReloadAccounts(r *http.Request) bool {
	return s.loopbackPeer(r) || s.tenantControlAuthorized || servesTenants(r) && s.drainControlAuthorized(r)
}

func (s Server) handleReloadAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.mayReloadAccounts(r) {
		http.Error(w, "reload-accounts is only available from loopback, and on a server with tenants to an administrator's token", http.StatusForbidden)
		return
	}
	loaded, scored, err := s.reloadAccounts(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.AccountRef.InvalidateUsageStatusCache()
	writeJSON(w, map[string]any{
		"ok":              true,
		"accounts":        loaded,
		"usage_refreshed": scored,
	})
}

func (s Server) handleAccountsAdmin(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		s.handleAccountDelete(w, r)
		return
	}
	s.handleAccounts(w, r)
}

// handleAccountsPublic is deliberately read-only. See handleAccountsAdmin.
func (s Server) handleAccountsPublic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "the public listener is read-only", http.StatusMethodNotAllowed)
		return
	}
	s.handleAccounts(w, r)
}

// handleAccountDelete removes one account from the stored-credential store, the
// Claude profile registry, or both, then reloads so the in-memory view matches.
//
// Deviates from this file's convention of gating destructive writes on loopback
// (handlePoolPin). Loopback-only would mean a shell ON the box,
// which is the exact cost this route exists to remove. It is admin-gated, the
// admin surface is not mounted on the public mux unless serve runs with
// public_admin (PATCHES §43.1) -- and then only a named admin-role token
// reaches it there -- and `confirm` must repeat the account id so a stray
// request cannot delete anything.
func (s Server) handleAccountDelete(w http.ResponseWriter, r *http.Request) {
	if s.AccountRef == nil {
		http.Error(w, "account store unavailable", http.StatusServiceUnavailable)
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("account"))
	if id == "" {
		http.Error(w, "account is required", http.StatusBadRequest)
		return
	}
	// provider scopes the removal to one store: "claude" the profile registry
	// alone, "codex" the stored-credential store alone and only a Codex account
	// (an OAuth login or an OpenAI API key) the whole name finds
	// (accounts.FindStoredByName). Another provider's key in that store is not
	// reached: this route removes only the stored record, and a Qwen Token
	// key's console credential would be left behind. Without provider both
	// stores are tried and the Codex match stays the loose one (FindStored), as
	// before, so `sr claude remove work --server` from an older client can
	// still take a Codex record whose email contains "work".
	provider := strings.TrimSpace(r.URL.Query().Get("provider"))
	if provider != "" && provider != "codex" && provider != "claude" {
		http.Error(w, "provider must be codex or claude", http.StatusBadRequest)
		return
	}
	// With provider, confirm repeats the id as "<provider>:<id>". A build
	// before §136 ignores provider and refuses any confirm but the bare id
	// here, before it touches a store, so a client that asked for one store
	// is refused there instead of getting both stores and the loose match.
	if provider == "" && r.URL.Query().Get("confirm") != id {
		http.Error(w, "confirm must repeat the account id", http.StatusBadRequest)
		return
	}
	if provider != "" && r.URL.Query().Get("confirm") != provider+":"+id {
		http.Error(w, "with provider, confirm must be the provider, a colon and the account id", http.StatusBadRequest)
		return
	}
	removeCodex := s.AccountRef.store.RemoveStored
	// heldAs is what a provider=codex removal found under the name instead of
	// a Codex account: another provider's key, or a Claude profile.
	var heldAs []string
	if provider == "codex" {
		removeCodex = func(name string) (accounts.StoredCodexAccount, bool, error) {
			account, ok, err := s.AccountRef.store.FindStoredByName(name)
			if ok && account.ProviderOrDefault() != accounts.ProviderCodex {
				heldAs = append(heldAs, string(account.ProviderOrDefault()))
			}
			if err != nil || !ok || account.ProviderOrDefault() != accounts.ProviderCodex {
				return accounts.StoredCodexAccount{}, false, err
			}
			return s.AccountRef.store.RemoveStoredKey(account.Email)
		}
	}

	// A removal is a credential mutation like an import, so it takes the same
	// path upstream's mutation sites do: the in-process install lock, then the
	// cross-process account transaction, publishing the new disk generation
	// before the first durable change. Without the publication a worker that
	// reloads on generation change (the supervisor model) keeps routing to the
	// removed account until something else bumps the generation.
	removedFrom := []string{}
	codexLabel := ""
	mutate := func() (bool, error) {
		if provider != "claude" {
			if account, ok, err := removeCodex(id); err != nil {
				return len(removedFrom) > 0, err
			} else if ok {
				removedFrom = append(removedFrom, "codex")
				codexLabel = account.DisplayName()
			}
		}
		if provider == "codex" {
			return len(removedFrom) > 0, nil
		}
		ok, err := s.AccountRef.claudeStore.RemoveProfile(id)
		if ok {
			removedFrom = append(removedFrom, "claude")
		}
		return len(removedFrom) > 0, err
	}
	if err := lockMutexContext(r.Context(), &s.AccountRef.installMu); err != nil {
		http.Error(w, "remove account", http.StatusServiceUnavailable)
		return
	}
	removeErr := publishAccountDiskMutation(r.Context(), s.AccountRef.store, func(string) error {
		return s.AccountRef.advanceDiskGeneration()
	}, mutate)
	// Released before reloadAccounts, which takes installMu itself.
	s.AccountRef.installMu.Unlock()
	if errors.Is(removeErr, accounts.ErrAmbiguousStoredName) {
		// The matches are not named: the import token may delete but must
		// not enumerate. Each record's stored key still selects it alone.
		http.Error(w, "more than one account has that name; name one by its id", http.StatusConflict)
		return
	}
	if removeErr != nil {
		http.Error(w, "remove account", http.StatusInternalServerError)
		return
	}
	if len(removedFrom) == 0 && provider == "codex" {
		// What the name is held as instead, so the client can name the command
		// that removes it. Only the kind of what answers to the name the caller
		// gave, never another record's name: the import token still cannot
		// enumerate.
		if _, ok := s.AccountRef.claudeStore.FindProfile(id); ok {
			heldAs = append(heldAs, "claude")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "account not found", "held_as": append([]string{}, heldAs...)})
		return
	}
	if len(removedFrom) == 0 {
		http.Error(w, "account not found", http.StatusNotFound)
		return
	}
	if _, _, err := s.reloadAccounts(r.Context()); err != nil {
		http.Error(w, "account removed but reload failed", http.StatusInternalServerError)
		return
	}
	// A cached usage-status snapshot would keep listing the removed account for
	// up to usageStatusCacheTTL; the generation bump also stops a sweep that
	// started before the removal from publishing it back.
	s.AccountRef.InvalidateUsageStatusCache()
	reply := map[string]any{"ok": true, "account": id, "removed_from": removedFrom}
	if codexLabel != "" {
		// The removed Codex record by the name views print, so a client that
		// named it by its stored key never has to print the key.
		reply["codex_label"] = codexLabel
	}
	writeJSON(w, reply)
}

func (s Server) reloadAccounts(ctx context.Context) (accountCount int, scoredCount int, err error) {
	if s.AccountRef == nil {
		return 0, 0, fmt.Errorf("account reload is not configured")
	}
	if err := lockMutexContext(ctx, &s.AccountRef.installMu); err != nil {
		return 0, 0, err
	}
	defer s.AccountRef.installMu.Unlock()
	transactionLock, err := lockAccountImportTransaction(ctx, s.AccountRef.store.StoreDir())
	if err != nil {
		return 0, 0, err
	}
	if _, rollbackErr := reconcileCompletedAccountRollback(ctx, s.AccountRef.store, advanceAccountDiskGeneration); rollbackErr != nil && !errors.Is(rollbackErr, errAccountRollbackIncomplete) {
		_ = transactionLock.Close()
		return 0, 0, rollbackErr
	}
	loaded, accountGeneration, err := s.AccountRef.ReloadSnapshot()
	if err != nil {
		_ = transactionLock.Close()
		return 0, 0, err
	}
	if s.SchedulerRef != nil {
		s.SchedulerRef.AdvanceAccountGenerationWithAccounts(accountGeneration, SchedulerAccounts(loaded))
	}
	if err := transactionLock.Close(); err != nil {
		return 0, 0, err
	}
	return s.finishAccountReload(ctx, loaded, accountGeneration)
}

func (s Server) finishAccountReload(ctx context.Context, loaded []accounts.Account, accountGeneration uint64) (int, int, error) {
	if s.SchedulerRef == nil {
		return len(loaded), 0, nil
	}
	// In team mode the vault owns these credentials and the broker picks the
	// account, so local scoring is both unnecessary and destructive: scoring
	// refreshes every OAuth account, the provider rotates the refresh token on
	// every use, and a second refresher invalidates the vault's chain (and vice
	// versa). Two refreshers permanently break each other's accounts.
	if s.CredentialBroker != nil {
		return len(loaded), 0, nil
	}
	scoreRevision := s.SchedulerRef.ScoreRevision()
	scoreAccounts := s.ScoreAccounts
	if scoreAccounts == nil {
		scoreAccounts = s.scoreAccounts
	}
	scores, scored := scoreAccounts(ctx, loaded)
	if scored == 0 {
		if s.Logger != nil {
			s.Logger.Warn("account reload usage score update skipped", "reason", "no fresh OAuth usage scores")
		}
		return len(loaded), scored, nil
	}
	scheduler := selectacct.NewScheduler(scores)
	if s.Sessions != nil {
		scheduler = scheduler.WithSessionCounts(SchedulerSessionCounts(s.Sessions))
	}
	if !s.SchedulerRef.SetForAccountGenerationAtScoreRevision(scheduler, accountGeneration, scoreRevision) {
		if s.Logger != nil {
			s.Logger.Debug("account reload usage score update discarded after a newer account reload")
		}
		return len(loaded), 0, nil
	}
	return len(loaded), scored, nil
}

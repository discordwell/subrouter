package proxy

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	agentkimi "github.com/discordwell/subrouter/internal/agents/kimi"
	"github.com/discordwell/subrouter/internal/providers"
)

const (
	maxAccountImportBodyBytes int64 = 128 << 10
	maxAccountImportAccounts        = 256
)

type accountImportRequest struct {
	Provider accounts.Provider            `json:"provider"`
	Codex    *accounts.StoredCodexAccount `json:"codex,omitempty"`
	Claude   *claudeAccountImport         `json:"claude,omitempty"`
	Kimi     *kimiAccountImport           `json:"kimi,omitempty"`
}

type claudeAccountImport struct {
	Name       string                     `json:"name"`
	Credential agentclaude.CredentialInfo `json:"credential"`
	Owner      agentclaude.LoginOwner     `json:"owner,omitzero"`
}

func (s Server) handleAccountImport(w http.ResponseWriter, r *http.Request) {
	if s.AccountRef == nil || s.CredentialBroker != nil {
		http.Error(w, "account import is not configured", http.StatusServiceUnavailable)
		return
	}
	switch r.Method {
	case http.MethodGet:
		providers := append([]string{"codex", "claude"}, keyedProviderNames()...)
		writeJSON(w, map[string]any{
			"ok":        true,
			"providers": providers,
		})
		return
	case http.MethodPost:
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if contentType := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type"))); !strings.HasPrefix(contentType, "application/json") {
		http.Error(w, "content type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	if r.ContentLength > maxAccountImportBodyBytes {
		http.Error(w, "account import body is too large", http.StatusRequestEntityTooLarge)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAccountImportBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			http.Error(w, "account import body is too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "invalid account import body", http.StatusBadRequest)
		return
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	var input accountImportRequest
	if err := decoder.Decode(&input); err != nil {
		s.rejectAccountImport(w, "invalid account import body: "+accountImportDecodeReason(err))
		return
	}
	if err := rejectTrailingJSON(decoder); err != nil {
		s.rejectAccountImport(w, "invalid account import body: "+accountImportDecodeReason(err))
		return
	}
	canonicalizeAccountImportProvider(&input)

	accountID, err := s.installImportedAccount(r.Context(), input)
	if err != nil {
		var validationErr *accountImportValidationError
		if errors.As(err, &validationErr) {
			s.rejectAccountImport(w, validationErr.Error())
			return
		}
		var capacityErr *accountImportCapacityError
		if errors.As(err, &capacityErr) {
			http.Error(w, capacityErr.Error(), http.StatusInsufficientStorage)
			return
		}
		var inventoryErr *accountImportInventoryUnavailableError
		if errors.As(err, &inventoryErr) {
			if s.Logger != nil {
				s.Logger.Warn("account import inventory unavailable", "source", inventoryErr.source, "error", inventoryErr.err)
			}
			http.Error(w, inventoryErr.Error(), http.StatusServiceUnavailable)
			return
		}
		var collisionErr *accounts.StorageKeyCollisionError
		if errors.As(err, &collisionErr) {
			http.Error(w, "account identifier conflicts with an existing account", http.StatusConflict)
			return
		}
		if s.Logger != nil {
			s.Logger.Warn("account import failed", "provider", input.Provider, "error", err)
		}
		http.Error(w, "account import failed", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{
		"ok":       true,
		"provider": input.Provider,
		"account":  accountID,
	})
}

// rejectAccountImport answers a 400 with the reason and records it, so a
// client that drifted from this server (an unknown JSON field, a stale
// payload shape) is diagnosable from either side instead of a bare status.
func (s Server) rejectAccountImport(w http.ResponseWriter, reason string) {
	if s.Logger != nil {
		s.Logger.Warn("account import rejected", "reason", reason)
	}
	http.Error(w, reason, http.StatusBadRequest)
}

// accountImportDecodeReason keeps the decoder's own message, which names an
// unknown field or the syntax problem, without echoing any payload bytes.
func accountImportDecodeReason(err error) string {
	if err == nil {
		return "malformed JSON"
	}
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return fmt.Sprintf("malformed JSON at offset %d", syntaxErr.Offset)
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		if typeErr.Field != "" {
			return fmt.Sprintf("field %q has the wrong type", typeErr.Field)
		}
		return "a field has the wrong type"
	}
	message := strings.TrimSpace(err.Error())
	if strings.HasPrefix(message, "json: unknown field ") {
		return message[len("json: "):] + " (client and server versions differ; update the older side)"
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return "malformed JSON"
	}
	return "malformed JSON"
}

func canonicalizeAccountImportProvider(input *accountImportRequest) {
	if input == nil {
		return
	}
	original := input.Provider
	owner, _, ok := providers.Find(original)
	if !ok || owner.Name == original {
		return
	}
	canonical := owner.Name
	if input.Codex != nil {
		originalPrefix := string(original) + ":"
		if strings.HasPrefix(input.Codex.Email, originalPrefix) {
			input.Codex.Email = string(canonical) + ":" + strings.TrimPrefix(input.Codex.Email, originalPrefix)
		}
		input.Codex.Provider = canonical
	}
	input.Provider = canonical
}

type accountImportValidationError struct {
	message string
}

func (e *accountImportValidationError) Error() string { return e.message }

func invalidAccountImport(message string) error {
	return &accountImportValidationError{message: message}
}

type accountImportCapacityError struct{}

func (*accountImportCapacityError) Error() string {
	return "account import pool has reached its capacity"
}

type accountImportInventoryUnavailableError struct {
	source string
	err    error
}

func (e *accountImportInventoryUnavailableError) Error() string {
	return fmt.Sprintf("account inventory unavailable for %s; repair that source before importing accounts", e.source)
}

func (e *accountImportInventoryUnavailableError) Unwrap() error { return e.err }

func rejectTrailingJSON(decoder *json.Decoder) error {
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("trailing JSON value")
		}
		return err
	}
	return nil
}

func (s Server) installImportedAccount(ctx context.Context, input accountImportRequest) (accountID string, err error) {
	return s.installAccountMutation(ctx, func() (string, func() error, error) {
		switch {
		case input.Provider == accounts.ProviderKimi && input.Kimi != nil:
			if input.Codex != nil || input.Claude != nil {
				return "", nil, invalidAccountImport("exactly one matching account payload is required")
			}
			label, credential, remove, err := validateKimiAccountImport(*input.Kimi)
			if err != nil {
				return "", nil, err
			}
			store := s.AccountRef.kimiStore()
			id, err := agentkimi.ManagedAccountID(label)
			if err != nil {
				return "", nil, invalidAccountImport("Kimi account label is invalid")
			}
			if remove {
				exists, err := store.ManagedAccountExists(label)
				if err != nil {
					return "", nil, err
				}
				if !exists {
					return "", nil, invalidAccountImport("managed Kimi account was not found")
				}
				return id, func() error {
					_, ok, err := store.RemoveManagedAccount(label)
					if err != nil {
						return err
					}
					if !ok {
						return errors.New("managed Kimi account disappeared during removal")
					}
					return nil
				}, nil
			}
			exists, err := store.ManagedAccountExists(label)
			if err != nil {
				return "", nil, err
			}
			if !exists {
				if err := s.ensureNewOAuthSourceAccountImportCapacity(ctx, accounts.ProviderKimi, id); err != nil {
					return "", nil, err
				}
			}
			return id, func() error {
				_, err := store.SaveManagedCredential(label, credential)
				return err
			}, nil
		case input.Provider == accounts.ProviderCodex || isKeyedProvider(input.Provider):
			if input.Codex == nil || input.Claude != nil || input.Kimi != nil {
				return "", nil, invalidAccountImport("exactly one matching account payload is required")
			}
			remoteCodexOAuth := input.Provider == accounts.ProviderCodex && !input.Codex.IsAPIKey()
			account, err := validateStoredAccountImportOrigin(input.Provider, *input.Codex, !remoteCodexOAuth)
			if err != nil {
				return "", nil, err
			}
			if remoteCodexOAuth {
				resolved, _, resolveErr := s.AccountRef.store.ResolveCodexOAuthAccount(account.Auth)
				if resolveErr != nil {
					return "", nil, resolveErr
				}
				account.Email = resolved.Email
			}
			canonicalID, err := s.ensureAccountImportCapacity(ctx, account.Email, false)
			if err != nil {
				return "", nil, err
			}
			account.Email = canonicalID
			return account.Email, func() error {
				if remoteCodexOAuth {
					return attestAndSaveTenantCodexOAuth(
						ctx, s.AccountRef.client, s.AccountRef.store, account,
						func(attested *accounts.StoredCodexAccount) error {
							if !accounts.SameCodexOAuthIdentity(account.Auth, attested.Auth) {
								return invalidAccountImport("Codex owner changed during transfer")
							}
							identity, identityErr := accounts.CodexOAuthIdentifier(attested.Auth)
							if identityErr != nil {
								return identityErr
							}
							attested.Email = identity
							validated, validateErr := validateStoredAccountImport(input.Provider, *attested)
							if validateErr == nil {
								validated.Email = canonicalID
								*attested = validated
							}
							return validateErr
						},
					)
				}
				return s.AccountRef.store.SaveStored(account)
			}, nil
		case input.Provider == accounts.ProviderClaude:
			if input.Claude != nil && input.Codex == nil && input.Kimi == nil {
				name, credential, err := validateClaudeAccountImport(*input.Claude)
				if err != nil {
					return "", nil, err
				}
				canonicalName, err := s.ensureAccountImportCapacity(ctx, name, true)
				if err != nil {
					return "", nil, err
				}
				return canonicalName, func() error {
					if err := s.AccountRef.claudeStore.ImportProfileCredential(canonicalName, credential); err != nil {
						return err
					}
					if err := s.AccountRef.claudeStore.NoteLoginOwner(ctx, canonicalName, credential.Version(), input.Claude.Owner); err != nil && s.Logger != nil {
						s.Logger.Warn("the owner of a new login was not written down; its first turn tells the organization again", "account", canonicalName, "error", err)
					}
					return nil
				}, nil
			}
			if input.Codex == nil || input.Claude != nil || input.Kimi != nil {
				return "", nil, invalidAccountImport("exactly one matching account payload is required")
			}
			account, err := validateStoredAccountImport(input.Provider, *input.Codex)
			if err != nil {
				return "", nil, err
			}
			canonicalID, err := s.ensureAccountImportCapacity(ctx, account.Email, false)
			if err != nil {
				return "", nil, err
			}
			account.Email = canonicalID
			return account.Email, func() error { return s.AccountRef.store.SaveStored(account) }, nil
		default:
			return "", nil, invalidAccountImport("unsupported account provider")
		}
	})
}

// installAccountMutation serializes validation and capacity checks with the
// disk mutation, then publishes the generation marker before touching any
// credential. Other workers that observe the marker block on the transaction
// lock until the credential mutation is complete.
func (s Server) installAccountMutation(
	ctx context.Context,
	prepare func() (accountID string, mutate func() error, err error),
) (accountID string, err error) {
	if err := lockMutexContext(ctx, &s.AccountRef.installMu); err != nil {
		return "", err
	}
	defer s.AccountRef.installMu.Unlock()
	transactionLock, err := lockAccountImportTransaction(ctx, s.AccountRef.store.StoreDir())
	if err != nil {
		return "", err
	}
	defer func() {
		if transactionLock != nil {
			if closeErr := transactionLock.Close(); err == nil {
				err = closeErr
			}
		}
	}()
	accountID, mutate, err := prepare()
	if err != nil {
		return "", err
	}
	if mutate == nil {
		return "", errors.New("account mutation is not configured")
	}
	if err := s.AccountRef.advanceDiskGeneration(); err != nil {
		return "", err
	}
	mutationErr := mutate()
	loaded, accountGeneration, reloadErr := s.AccountRef.ReloadSnapshot()
	if reloadErr == nil {
		if s.SchedulerRef != nil {
			s.SchedulerRef.AdvanceAccountGenerationWithAccounts(accountGeneration, SchedulerAccounts(loaded))
		}
	}
	closeErr := transactionLock.Close()
	transactionLock = nil
	// The durable mutation may have succeeded even when snapshot reload did
	// not. Invalidate only after releasing the cross-process transaction lock:
	// a usage sweep holds this cache mutex while refresh may acquire that lock.
	s.AccountRef.InvalidateUsageStatusCache()
	var finishErr error
	if reloadErr == nil {
		_, _, finishErr = s.finishAccountReload(ctx, loaded, accountGeneration)
	}
	if err := errors.Join(mutationErr, reloadErr, closeErr, finishErr); err != nil {
		return "", err
	}
	return accountID, nil
}

func (s Server) ensureAccountImportCapacity(ctx context.Context, accountID string, claudeProfile bool) (string, error) {
	stored, err := s.AccountRef.store.ListStored()
	if err != nil {
		return "", err
	}
	profiles := s.AccountRef.claudeStore.ListProfiles()
	if claudeProfile {
		for _, profile := range profiles {
			if strings.EqualFold(profile.Name, accountID) {
				return profile.Name, nil
			}
		}
	} else {
		for _, account := range stored {
			if strings.EqualFold(account.Email, accountID) {
				return account.Email, nil
			}
		}
	}
	_, count, err := s.accountImportInventory(ctx)
	if err != nil {
		return "", err
	}
	if count >= maxAccountImportAccounts {
		return "", &accountImportCapacityError{}
	}
	return accountID, nil
}

func (s Server) ensureNewOAuthSourceAccountImportCapacity(ctx context.Context, provider accounts.Provider, accountID string) error {
	for _, source := range s.AccountRef.oauthSources {
		if source.Provider() != provider {
			continue
		}
		if inventory, ok := source.(oauthAccountDurableInventory); ok {
			ids, err := inventory.AccountInventoryIDs(ctx)
			if err != nil {
				return err
			}
			for _, existingID := range ids {
				if strings.EqualFold(existingID, accountID) {
					return &accounts.StorageKeyCollisionError{
						Identifier:         accountID,
						ExistingIdentifier: existingID,
					}
				}
			}
		}
	}
	all, count, err := s.accountImportInventory(ctx)
	if err != nil {
		return err
	}
	for _, account := range all {
		if account.Provider == provider && strings.EqualFold(account.ID, accountID) {
			return &accounts.StorageKeyCollisionError{
				Identifier:         accountID,
				ExistingIdentifier: account.ID,
			}
		}
	}
	if count >= maxAccountImportAccounts {
		return &accountImportCapacityError{}
	}
	return nil
}

// accountImportInventory reads every credential source while the caller holds
// the cross-process import transaction. Counting the in-memory snapshot here
// makes the limit order-dependent and lets another worker's completed import,
// or an OAuth-source account, disappear from the capacity decision.
type oauthAccountInventoryCounter interface {
	AccountInventoryCount(context.Context) (int, error)
}

type oauthAccountDurableInventory interface {
	AccountInventoryIDs(context.Context) ([]string, error)
}

func (s Server) accountImportInventory(ctx context.Context) ([]accounts.Account, int, error) {
	stored, err := s.AccountRef.store.ListStored()
	if err != nil {
		return nil, 0, err
	}
	all, err := s.AccountRef.store.List()
	if err != nil {
		return nil, 0, err
	}
	profileCount, err := s.AccountRef.claudeStore.ProfileInventoryCount()
	if err != nil {
		return nil, 0, &accountImportInventoryUnavailableError{source: "claude", err: err}
	}
	count := len(stored) + len(s.AccountRef.store.Unreadable()) + profileCount
	claudeAccounts, _ := s.AccountRef.claudeStore.ListAccounts(ctx)
	all = append(all, claudeAccounts...)
	for _, source := range s.AccountRef.oauthSources {
		sourceAccounts, sourceErr := source.ListAccounts(ctx)
		all = append(all, sourceAccounts...)
		sourceCount := len(sourceAccounts)
		if counter, ok := source.(oauthAccountInventoryCounter); ok {
			durableCount, countErr := counter.AccountInventoryCount(ctx)
			if countErr != nil {
				// A multi-account store has an unbounded unknown size when its
				// durable inventory cannot be read. New distinct imports must
				// fail closed; callers establish in-place repairs before here.
				return nil, 0, &accountImportInventoryUnavailableError{source: string(source.Provider()), err: countErr}
			}
			if durableCount > sourceCount {
				sourceCount = durableCount
			}
		} else if sourceErr != nil {
			// A single-credential source (Grok) returns no account when its
			// credential is unreadable. Reserve its slot.
			sourceCount++
		}
		count += sourceCount
	}
	return all, count, nil
}

func validateStoredAccountImport(provider accounts.Provider, account accounts.StoredCodexAccount) (accounts.StoredCodexAccount, error) {
	return validateStoredAccountImportOrigin(provider, account, true)
}

func validateStoredAccountImportOrigin(provider accounts.Provider, account accounts.StoredCodexAccount, requireTrustedOrigin bool) (accounts.StoredCodexAccount, error) {
	account.Email = strings.TrimSpace(account.Email)
	if account.Email == "" || strings.HasPrefix(account.Email, ".") || len(account.Email) > 320 || strings.ContainsAny(account.Email, "/\\") || containsTerminalControl(account.Email) {
		return account, invalidAccountImport("account identifier is invalid")
	}
	account.Provider = provider
	account.AddedAt = time.Now().UTC().Format(time.RFC3339)
	account.Breadcrumbs = nil
	account.Auth.RefreshFailure = nil
	if account.IsAPIKey() {
		if account.Auth.Tokens != nil || strings.TrimSpace(account.Auth.OpenAIAPIKey) == "" {
			return account, invalidAccountImport("API-key account payload is invalid")
		}
		prefix := string(provider) + ":"
		if provider == accounts.ProviderCodex {
			prefix = "apikey:"
		}
		if !strings.HasPrefix(account.Email, prefix) || strings.TrimSpace(strings.TrimPrefix(account.Email, prefix)) == "" {
			return account, invalidAccountImport("API-key account label does not match its provider")
		}
		if provider == accounts.ProviderCodex && !strings.HasPrefix(account.Auth.OpenAIAPIKey, "sk-") {
			return account, invalidAccountImport("Codex API key format is invalid")
		}
		account.Auth.AuthMode = "apikey"
		return account, nil
	}
	if provider != accounts.ProviderCodex || account.Auth.Tokens == nil || account.Auth.OpenAIAPIKey != "" {
		return account, invalidAccountImport("OAuth account payload is invalid")
	}
	if requireTrustedOrigin &&
		account.OAuthCredentialOrigin != accounts.CodexOAuthOriginIsolatedServerLogin &&
		account.OAuthCredentialOrigin != accounts.CodexOAuthOriginServerAttested {
		return account, invalidAccountImport("OAuth account payload must come from an isolated server login")
	}
	tokens := account.Auth.Tokens
	if strings.TrimSpace(tokens.AccessToken) == "" || strings.TrimSpace(tokens.RefreshToken) == "" || strings.TrimSpace(tokens.IDToken) == "" {
		return account, invalidAccountImport("OAuth account payload is incomplete")
	}
	if !accounts.CodexIdentifierMatchesAuth(account.Email, account.Auth) {
		return account, invalidAccountImport("OAuth identity does not match the account identifier")
	}
	if expiresAt, ok := accounts.JWTExpiryMillis(tokens.AccessToken); !ok || expiresAt <= time.Now().UnixMilli() {
		return account, invalidAccountImport("OAuth access token is not fresh")
	}
	return account, nil
}

func attestTenantCodexOAuth(ctx context.Context, client *http.Client, account accounts.StoredCodexAccount) (accounts.StoredCodexAccount, error) {
	if account.Auth.Tokens == nil ||
		strings.TrimSpace(account.Auth.Tokens.AccessToken) == "" ||
		strings.TrimSpace(account.Auth.Tokens.RefreshToken) == "" ||
		strings.TrimSpace(account.Auth.Tokens.IDToken) == "" {
		return account, invalidAccountImport("OAuth account payload is incomplete")
	}
	submittedRefreshToken := account.Auth.Tokens.RefreshToken
	refreshed, err := accounts.RefreshCodexAuth(ctx, client, account.Auth)
	if err != nil {
		return account, invalidAccountImport("OAuth credential transfer could not be attested by the server")
	}
	if refreshed.Tokens == nil || subtle.ConstantTimeCompare(
		[]byte(refreshed.Tokens.RefreshToken), []byte(submittedRefreshToken),
	) == 1 {
		return account, invalidAccountImport("OAuth provider did not rotate the submitted credential")
	}
	account.Auth = refreshed
	account.OAuthCredentialOrigin = accounts.CodexOAuthOriginServerAttested
	return account, nil
}

func containsTerminalControl(value string) bool {
	for _, char := range value {
		if unicode.IsControl(char) || unicode.In(char, unicode.Cf, unicode.Zl, unicode.Zp) {
			return true
		}
	}
	return false
}

func validateClaudeAccountImport(input claudeAccountImport) (string, agentclaude.CredentialInfo, error) {
	name := strings.TrimSpace(input.Name)
	if name == "" || len(name) > 320 || strings.ContainsAny(name, "\r\n\x00/\\") {
		return "", input.Credential, invalidAccountImport("Claude profile name is invalid")
	}
	if err := agentclaude.ValidateProfileNameAllowEmail(name); err != nil {
		return "", input.Credential, invalidAccountImport("Claude profile name is invalid")
	}
	if owner := input.Owner; len(owner.Email)+len(owner.Organization) > 640 || containsTerminalControl(owner.Email+owner.Organization) {
		return "", input.Credential, invalidAccountImport("Claude login owner is invalid")
	}
	if err := input.Credential.Validate(); err != nil {
		// A refreshable OAuth pair or a long-lived setup token with a future
		// expiry; anything else is incomplete.
		return "", input.Credential, invalidAccountImport("Claude OAuth payload is incomplete")
	}
	return name, input.Credential, nil
}

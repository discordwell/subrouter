package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
	agentqwen "github.com/discordwell/subrouter/internal/agents/qwen"
)

func (r *AccountRef) qwenRoot() string {
	if r != nil && strings.TrimSpace(r.qwenConsoleRoot) != "" {
		return r.qwenConsoleRoot
	}
	if r != nil {
		return agentqwen.ConsoleRootForStore(r.store)
	}
	return agentqwen.DefaultConsoleRoot()
}

func (s Server) handleQwenConsoleImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var input struct {
		AccountID  string                      `json:"account_id"`
		Credential agentqwen.ConsoleCredential `json:"credential"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&input); err != nil {
		http.Error(w, "invalid Qwen console credential", http.StatusBadRequest)
		return
	}
	accountID := strings.TrimSpace(input.AccountID)
	found := false
	for _, account := range s.accountListContext(r.Context()) {
		if account.ID == accountID && account.Provider == accounts.ProviderQwenToken && account.AuthMode == accounts.AuthModeAPIKey {
			found = true
			break
		}
	}
	if !found {
		http.Error(w, "Qwen Token Plan account not found", http.StatusNotFound)
		return
	}
	if input.Credential.Account != "" && !validTenantAccountText(input.Credential.Account) {
		http.Error(w, "invalid Qwen console account label", http.StatusBadRequest)
		return
	}
	root := agentqwen.DefaultConsoleRoot()
	if s.AccountRef != nil {
		if err := saveQwenConsoleCredentialMutation(r.Context(), s.AccountRef, accountID, input.Credential); err != nil {
			http.Error(w, "could not save Qwen console credential", http.StatusBadRequest)
			return
		}
	} else if err := agentqwen.SaveConsoleCredentialIn(root, accountID, input.Credential); err != nil {
		http.Error(w, "could not save Qwen console credential", http.StatusBadRequest)
		return
	}
	if s.AccountRef != nil {
		s.AccountRef.InvalidateUsageStatusCache()
	}
	w.WriteHeader(http.StatusNoContent)
}

func saveQwenConsoleCredentialMutation(
	ctx context.Context,
	ref *AccountRef,
	accountID string,
	credential agentqwen.ConsoleCredential,
) (err error) {
	if err := lockMutexContext(ctx, &ref.installMu); err != nil {
		return err
	}
	defer ref.installMu.Unlock()
	transactionLock, err := lockAccountImportTransaction(ctx, ref.store.StoreDir())
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, transactionLock.Close()) }()
	if _, err := reconcileCompletedAccountRollback(ctx, ref.store, advanceAccountDiskGeneration); err != nil {
		return err
	}
	stored, found, err := ref.store.FindStored(accountID)
	if err != nil {
		return err
	}
	if !found || stored.Email != accountID || stored.ProviderOrDefault() != accounts.ProviderQwenToken || stored.IsAPIKey() == false {
		return errors.New("Qwen Token Plan account changed before console credential save")
	}
	if err := ref.advanceDiskGeneration(); err != nil {
		return err
	}
	return restoreTenantQwenConsoleDurably(ref.qwenRoot(), accountID, credential, syncAccountStateDir)
}

func qwenPlanProvider(provider accounts.Provider) bool {
	switch provider {
	case accounts.ProviderQwen, accounts.ProviderQwenToken, accounts.ProviderQwenAnthropic:
		return true
	default:
		return false
	}
}

package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
)

// A command that changes a login says so first, so that the daemon looks even when the command is then cut short. One that
// cannot say so changes nothing.
func TestPublishAccountDiskMutationPublishesBeforeMutation(t *testing.T) {
	for _, fails := range []error{nil, errors.New("generation unavailable")} {
		published, changed := false, false
		err := publishAccountDiskMutation(context.Background(), conventionalAccountStore(t.TempDir()),
			func(string) error { published = true; return fails },
			func() (bool, error) {
				if changed = true; !published {
					t.Error("the login was changed before the daemon was told")
				}
				return true, nil
			})
		if !errors.Is(err, fails) || changed != (fails == nil) {
			t.Errorf("telling the daemon gave %v: changed %t, %v", fails, changed, err)
		}
	}
}

func TestPublishAccountDiskMutationAcceptsCommittedClaudeRemoval(t *testing.T) {
	committedErr := fmt.Errorf("%w: injected directory sync failure", agentclaude.ErrProfileRegistryWriteCommitted)
	err := publishAccountDiskMutation(
		context.Background(), conventionalAccountStore(t.TempDir()), advanceAccountDiskGeneration,
		func() (bool, error) { return true, committedErr },
	)
	if err != nil {
		t.Fatalf("committed ordinary Claude removal = %v", err)
	}
	err = publishAccountDiskMutation(
		context.Background(), conventionalAccountStore(t.TempDir()), advanceAccountDiskGeneration,
		func() (bool, error) { return false, committedErr },
	)
	if !errors.Is(err, agentclaude.ErrProfileRegistryWriteCommitted) {
		t.Fatalf("uncommitted Claude removal error = %v", err)
	}
}

func TestOpenAccountRefDoesNotLoadCredentialsWhileRollbackMarkerExists(t *testing.T) {
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email: "apikey:must-not-load", Provider: accounts.ProviderCodex,
		Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-secret"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := setAccountRollbackActive(store.StoreDir()); err != nil {
		t.Fatal(err)
	}
	ref, err := OpenAccountRef(store, agentclaude.Store{Dir: t.TempDir()}, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	if got := ref.All(); len(got) != 0 {
		t.Fatalf("new worker loaded credentials behind rollback marker: %+v", got)
	}
}

// A failed sign-in of a build from before 2026-12-26 could leave a journal of a
// kind that only that build knows. It holds up no other account.
func TestAJournalOfAnOlderBuildIsSetAside(t *testing.T) {
	root := t.TempDir()
	claudeStore := agentclaude.Store{Dir: root}
	if err := claudeStore.ImportProfileCredential("work", agentclaude.CredentialInfo{AccessToken: "access", RefreshToken: "refresh"}); err != nil {
		t.Fatal(err)
	}
	left := func() {
		t.Helper()
		if err := os.WriteFile(accountRollbackActivePath(root), []byte(`{"version":2,"target":"claude-unpublished-profile","target_id":"gone","progress":"prepared"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	left()
	ref, err := OpenAccountRef(accounts.CodexStore{Dir: filepath.Join(root, "accounts")}, claudeStore, http.DefaultClient)
	if err != nil || len(ref.All()) != 1 {
		t.Fatalf("the daemon starts with %+v (%v), want its account", ref.All(), err)
	}
	left() // by an older command beside the daemon that runs
	if _, _, err := ref.reloadIfDiskGenerationChanged(context.Background()); err != nil || len(ref.All()) != 1 {
		t.Fatalf("the daemon goes on with %+v (%v), want its account", ref.All(), err)
	}
}

func TestAccountRefEvictsCredentialSnapshotWhileRollbackMarkerExists(t *testing.T) {
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	storeDir := store.StoreDir()
	credential := accounts.StoredCodexAccount{
		Email: "apikey:must-evict", Provider: accounts.ProviderCodex,
		Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-secret"},
	}
	if err := store.SaveStored(credential); err != nil {
		t.Fatal(err)
	}
	ref, err := OpenAccountRef(store, agentclaude.Store{Dir: t.TempDir()}, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	if got := ref.All(); len(got) != 1 {
		t.Fatalf("initial accounts = %+v", got)
	}
	if err := setAccountRollbackActive(storeDir); err != nil {
		t.Fatal(err)
	}
	reloaded, _, err := ref.reloadIfDiskGenerationChanged(context.Background())
	if !errors.Is(err, errAccountRollbackIncomplete) {
		t.Fatalf("rollback reload error = %v, want incomplete rollback", err)
	}
	if !reloaded {
		t.Fatal("rollback marker did not evict the live worker snapshot")
	}
	if got := ref.All(); len(got) != 0 {
		t.Fatalf("worker retained credential during rollback: %+v", got)
	}
	// Even without a generation change, the durable marker remains a direct
	// fail-closed signal after a crash.
	if reloaded, _, err := ref.reloadIfDiskGenerationChanged(context.Background()); reloaded || !errors.Is(err, errAccountRollbackIncomplete) {
		t.Fatalf("already-evicted snapshot reload = %v, err=%v", reloaded, err)
	}
}

func TestCompletedAccountRollbackJournalSelfReconciles(t *testing.T) {
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email: "apikey:unrelated", Provider: accounts.ProviderCodex,
		Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-secret"},
	}); err != nil {
		t.Fatal(err)
	}
	ref, err := OpenAccountRef(store, agentclaude.Store{Dir: t.TempDir()}, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	if err := setAccountRollbackActive(store.StoreDir()); err != nil {
		t.Fatal(err)
	}
	if err := markAccountRollbackRemoved(store.StoreDir()); err != nil {
		t.Fatal(err)
	}
	reloaded, _, err := ref.reloadIfDiskGenerationChanged(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded {
		t.Fatal("completed rollback reconciliation did not reload account generation")
	}
	if active, err := accountRollbackActive(store.StoreDir()); err != nil || active {
		t.Fatalf("completed rollback journal remained active: active=%v err=%v", active, err)
	}
	if got := ref.All(); len(got) != 1 || got[0].ID != "apikey:unrelated" {
		t.Fatalf("reconciliation did not restore unaffected account snapshot: %+v", got)
	}
}

func TestPreparedTenantClaudeDeleteJournalCompletesAcrossCrash(t *testing.T) {
	for _, registryRemoved := range []bool{false, true} {
		name := "after the login went"
		if registryRemoved {
			name = "after the name went"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			journalDir := filepath.Join(root, "accounts")
			claudeStore := agentclaude.Store{Dir: filepath.Join(root, "claude-store")}
			instancePath, err := claudeStore.CreateProfile("work")
			if err != nil {
				t.Fatal(err)
			}
			if err := claudeStore.ImportProfileCredential("work", agentclaude.CredentialInfo{
				AccessToken: "must-delete", RefreshToken: "must-delete-refresh",
			}); err != nil {
				t.Fatal(err)
			}
			snapshot, found, err := claudeStore.SnapshotProfileRemovalContext(t.Context(), "work")
			if err != nil || !found {
				t.Fatalf("snapshot = found %v, err %v", found, err)
			}
			if err := advanceAccountDiskGeneration(journalDir); err != nil {
				t.Fatal(err)
			}
			if _, found, err := prepareClaudeProfileDelete(t.Context(), journalDir, "work", claudeStore, snapshot); err != nil || !found {
				t.Fatalf("prepare delete = found %v, err %v", found, err)
			}
			if err := os.Remove(filepath.Join(instancePath, ".credentials.json")); err != nil {
				t.Fatal(err)
			}
			if registryRemoved {
				mutateClaudeRegistryForRollbackTest(t, claudeStore, func(profiles map[string]agentclaude.Profile) {
					delete(profiles, "work")
				})
			}
			installFakeClaudeSecurityForRollbackTest(t)

			reconciled, err := reconcileCompletedAccountRollback(t.Context(), conventionalAccountStore(journalDir), advanceAccountDiskGeneration)
			if err != nil || !reconciled {
				t.Fatalf("restart reconciliation = reconciled %v, err %v", reconciled, err)
			}
			if _, found := claudeStore.FindProfile("work"); found {
				t.Fatal("restart retained deleted Claude registry entry")
			}
			if active, err := accountRollbackActive(journalDir); err != nil || active {
				t.Fatalf("completed delete marker = active %v, err %v", active, err)
			}
		})
	}
}

func TestPreparedTenantClaudeDeleteJournalAbortsSameDirectoryReplacement(t *testing.T) {
	root := t.TempDir()
	journalDir := filepath.Join(root, "accounts")
	claudeStore := agentclaude.Store{Dir: filepath.Join(root, "claude-store")}
	if err := claudeStore.ImportProfileCredential("work", agentclaude.CredentialInfo{
		AccessToken: "old-access", RefreshToken: "old-refresh",
	}); err != nil {
		t.Fatal(err)
	}
	snapshot, found, err := claudeStore.SnapshotProfileRemovalContext(t.Context(), "work")
	if err != nil || !found {
		t.Fatalf("snapshot = found %v, err %v", found, err)
	}
	if err := advanceAccountDiskGeneration(journalDir); err != nil {
		t.Fatal(err)
	}
	if _, found, err := prepareClaudeProfileDelete(t.Context(), journalDir, "work", claudeStore, snapshot); err != nil || !found {
		t.Fatalf("prepare delete = found %v, err %v", found, err)
	}
	if err := claudeStore.ImportProfileCredential("work", agentclaude.CredentialInfo{
		AccessToken: "replacement-access", RefreshToken: "replacement-refresh",
	}); err != nil {
		t.Fatal(err)
	}

	reconciled, err := reconcileCompletedAccountRollback(t.Context(), conventionalAccountStore(journalDir), advanceAccountDiskGeneration)
	if err != nil || !reconciled {
		t.Fatalf("replacement reconciliation = reconciled %v, err %v", reconciled, err)
	}
	if active, err := accountRollbackActive(journalDir); err != nil || active {
		t.Fatalf("replacement marker = active %v, err %v", active, err)
	}
	credential, err := claudeStore.ReadCredential(t.Context(), claudeStore.ClaudeConfigDir("work"))
	if err != nil || credential == nil || credential.AccessToken != "replacement-access" {
		t.Fatalf("replacement changed by reconciliation: credential=%+v err=%v", credential, err)
	}
}

func mutateClaudeRegistryForRollbackTest(t *testing.T, store agentclaude.Store, mutate func(map[string]agentclaude.Profile)) {
	t.Helper()
	body, err := os.ReadFile(store.ProfilesPath())
	if err != nil {
		t.Fatal(err)
	}
	var registry struct {
		Active   string                         `json:"active,omitempty"`
		Profiles map[string]agentclaude.Profile `json:"profiles"`
	}
	if err := json.Unmarshal(body, &registry); err != nil {
		t.Fatal(err)
	}
	mutate(registry.Profiles)
	body, err = json.MarshalIndent(registry, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	body = append(body, '\n')
	if err := os.WriteFile(store.ProfilesPath(), body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func installFakeClaudeSecurityForRollbackTest(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "darwin" {
		return ""
	}
	fakeBin := t.TempDir()
	recordPath := filepath.Join(fakeBin, "security-record")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$SUBROUTER_ROLLBACK_KEYCHAIN_RECORD\"\nexit 0\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "security"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SUBROUTER_ROLLBACK_KEYCHAIN_RECORD", recordPath)
	return recordPath
}

func TestAccountRefKeepsServingCompleteSnapshotDuringPublishedMutation(t *testing.T) {
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	seed := accounts.StoredCodexAccount{
		Email: "apikey:seed", Provider: accounts.ProviderCodex,
		Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-seed"},
	}
	if err := store.SaveStored(seed); err != nil {
		t.Fatal(err)
	}
	ref, err := OpenAccountRef(store, agentclaude.Store{Dir: t.TempDir()}, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	held, err := lockAccountImportTransaction(context.Background(), store.StoreDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := advanceAccountDiskGeneration(store.StoreDir()); err != nil {
		_ = held.Close()
		t.Fatal(err)
	}
	added := accounts.StoredCodexAccount{
		Email: "apikey:added", Provider: accounts.ProviderCodex,
		Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-added"},
	}
	if err := store.SaveStored(added); err != nil {
		_ = held.Close()
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	reloaded, _, err := ref.reloadIfDiskGenerationChanged(ctx)
	if err != nil || reloaded {
		_ = held.Close()
		t.Fatalf("in-flight mutation reload = %v, %v, want false/nil", reloaded, err)
	}
	if len(ref.All()) != 1 {
		_ = held.Close()
		t.Fatalf("in-flight mutation exposed partial snapshot: %+v", ref.All())
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	reloaded, _, err = ref.reloadIfDiskGenerationChanged(context.Background())
	if err != nil || !reloaded {
		t.Fatalf("completed mutation reload = %v, %v, want true/nil", reloaded, err)
	}
	if len(ref.All()) != 2 {
		t.Fatalf("completed mutation snapshot = %+v", ref.All())
	}
}

func TestOlderUsageRefreshCannotOverwriteNewerAccountReload(t *testing.T) {
	accountStore := accounts.CodexStore{Dir: t.TempDir()}
	initialStored := proxyStoredOAuthAccount("old@example.com", "old", time.Now().Add(time.Hour))
	addedStored := proxyStoredOAuthAccount("new@example.com", "new", time.Now().Add(time.Hour))
	if err := accountStore.SaveStored(initialStored); err != nil {
		t.Fatal(err)
	}
	initial, err := accountStore.List()
	if err != nil {
		t.Fatal(err)
	}
	ref := NewAccountRef(accountStore, initial, nil)
	schedulerRef := selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{{
		AccountID: "old@example.com", Headroom: 0.9, ShortHeadroom: 0.9,
	}}))
	schedulerRef.SetUpdatedAt(time.Time{})
	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	refreshDone := make(chan struct{})
	server := Server{
		AccountRef:    ref,
		SchedulerRef:  schedulerRef,
		UsageScoreTTL: time.Nanosecond,
		ScoreAccounts: func(_ context.Context, available []accounts.Account) ([]selectacct.Score, int) {
			if len(available) == 1 {
				close(refreshStarted)
				<-releaseRefresh
				return []selectacct.Score{{
					AccountID: "old@example.com", Headroom: 0.1, ShortHeadroom: 0.1,
				}}, 1
			}
			return []selectacct.Score{
				{AccountID: "old@example.com", Headroom: 0.8, ShortHeadroom: 0.8},
				{AccountID: "new@example.com", Headroom: 0.42, ShortHeadroom: 0.42},
			}, 2
		},
	}
	go func() {
		server.refreshUsageScoresIfStale(context.Background())
		close(refreshDone)
	}()
	select {
	case <-refreshStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("usage refresh did not start")
	}

	if err := accountStore.SaveStored(addedStored); err != nil {
		t.Fatal(err)
	}
	if _, _, err := server.reloadAccounts(context.Background()); err != nil {
		t.Fatal(err)
	}
	close(releaseRefresh)
	select {
	case <-refreshDone:
	case <-time.After(5 * time.Second):
		t.Fatal("usage refresh did not finish")
	}

	got := schedulerRef.Get().ScoreFor(accounts.ProviderCodex, "new@example.com")
	if got.Headroom != 0.42 {
		t.Fatalf("older refresh overwrote reloaded scheduler: new-account headroom = %v, want 0.42", got.Headroom)
	}
}

func TestGenericReloadPreservesUnchangedTerminalCredentialState(t *testing.T) {
	store := accounts.CodexStore{Dir: t.TempDir()}
	stored := proxyStoredOAuthAccount("dead@example.com", "dead", time.Now().Add(time.Hour))
	if err := store.SaveStored(stored); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	account := loaded[0]
	ref := NewAccountRef(store, loaded, nil)
	scheduler := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	ref.noteCredResult(account, errors.New("invalid_grant"))
	scheduler.MarkExhaustedUntil(account.Provider, account.ID, "", time.Now().Add(time.Hour))
	server := Server{AccountRef: ref, SchedulerRef: scheduler, CredentialBroker: &fakeCredentialBroker{}}

	if _, _, err := server.reloadAccounts(context.Background()); err != nil {
		t.Fatal(err)
	}

	if _, dead := ref.terminalCredFailure(account); !dead {
		t.Fatal("generic reload cleared an unchanged terminal credential failure")
	}
	if _, exhausted := scheduler.ExhaustedUntilFor(account.Provider, account.ID, ""); !exhausted {
		t.Fatal("generic reload cleared an unchanged credential exclusion")
	}
}

// A Token Plan key has two doors, and a refusal at one of them rests it at both.
func TestQwenAnthropicUnauthorizedMarksSharedTokenPlanCredential(t *testing.T) {
	for _, tc := range []struct {
		storedProvider accounts.Provider
		spent          bool
	}{
		{accounts.ProviderQwenToken, false}, {accounts.ProviderQwenAnthropic, false}, {accounts.ProviderQwenToken, true},
	} {
		t.Run(fmt.Sprintf("%s spent=%v", tc.storedProvider, tc.spent), func(t *testing.T) {
			stored := accounts.Account{
				ID: "qwen-token:work", Provider: tc.storedProvider,
				AuthMode: accounts.AuthModeAPIKey, Token: "shared-key",
			}
			requestAccount := stored
			requestAccount.Provider = accounts.ProviderQwenAnthropic
			ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, []accounts.Account{stored}, nil)
			scheduler := selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{{
				AccountID: stored.ID, Provider: accounts.ProviderQwenToken, Headroom: 1, ShortHeadroom: 1,
			}}))
			server := Server{AccountRef: ref, SchedulerRef: scheduler}.normalized()

			least := time.Duration(0)
			if tc.spent {
				server.markAccountExhaustedFromResponseForAccount(requestAccount, "", http.StatusForbidden, http.Header{})
			} else {
				server.markAccountExhaustedCredentialForAccount(requestAccount)
				least = 50 * time.Minute
			}
			until, blocked := scheduler.ExhaustedUntilFor(accounts.ProviderQwenToken, stored.ID, "")
			if !blocked || time.Until(until) < least {
				t.Fatalf("the shared key is not left out after a refusal at the other door: blocked=%v until=%v", blocked, until)
			}
		})
	}
}

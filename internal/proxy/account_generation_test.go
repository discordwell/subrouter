package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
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

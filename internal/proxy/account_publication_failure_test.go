package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	agentkimi "github.com/discordwell/subrouter/internal/agents/kimi"
	"github.com/discordwell/subrouter/selectacct"
)

type transactionLockingOAuthSource struct {
	storeDir string
	entered  chan struct{}
	once     sync.Once
	account  accounts.Account
}

func (s *transactionLockingOAuthSource) Provider() accounts.Provider {
	return accounts.ProviderKimi
}

func (s *transactionLockingOAuthSource) ListAccounts(context.Context) ([]accounts.Account, error) {
	return []accounts.Account{s.account}, nil
}

func (s *transactionLockingOAuthSource) RefreshAccount(ctx context.Context, _ *http.Client, account accounts.Account) (accounts.Account, error) {
	s.once.Do(func() { close(s.entered) })
	lock, err := lockAccountImportTransaction(ctx, s.storeDir)
	if err != nil {
		return account, err
	}
	if err := lock.Close(); err != nil {
		return account, err
	}
	return account, nil
}

func publicationFailingAccountServer(t *testing.T) (Server, accounts.CodexStore, agentclaude.Store, agentkimi.Store, error) {
	t.Helper()
	root := t.TempDir()
	codexStore := accounts.CodexStore{Dir: filepath.Join(root, "codex", "accounts")}
	claudeStore := agentclaude.Store{Dir: filepath.Join(root, "claude")}
	kimiStore := agentkimi.Store{
		Path:       filepath.Join(root, "kimi", "cli.json"),
		ManagedDir: filepath.Join(root, "kimi", "managed"),
	}
	ref := NewAccountRef(codexStore, nil, nil)
	ref.claudeStore = claudeStore
	ref.oauthSources = []OAuthAccountSource{kimiStore}
	want := errors.New("generation publication unavailable")
	ref.publishGenerationForTest = func(string) error { return want }
	return Server{AccountRef: ref}, codexStore, claudeStore, kimiStore, want
}

// When the other workers can't be told of a change, the change is taken back: by the administrator's door and by a tenant's.
func TestAccountImportPublicationFailurePreservesCredentials(t *testing.T) {
	const owner = "owner@example.com"
	login := func(access string) accounts.StoredCodexAccount {
		return proxyStoredOAuthAccount(owner, access, time.Now().Add(time.Hour))
	}
	key := func(name, secret string) accounts.StoredCodexAccount {
		return accounts.StoredCodexAccount{Email: name, Label: "work", Provider: accounts.ProviderCodex, Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: secret}}
	}
	claude := func(word string) agentclaude.CredentialInfo {
		return agentclaude.CredentialInfo{AccessToken: word + "-access", RefreshToken: word + "-refresh"}
	}
	kimi := func(word string) agentkimi.CredentialInfo {
		return agentkimi.CredentialInfo{AccessToken: word + "-access", RefreshToken: word + "-refresh", OAuthDeviceID: "0123456789abcdef", ExpiresAt: time.Now().Add(time.Hour)}
	}
	codexBefore, codexAfter := login("before"), login("after")
	tokenAfter := codexAfter.Auth.Tokens
	keyBefore, keyAfter := key("apikey:openai-apikey:work", "sk-before"), key("apikey:openai-apikey:work", "sk-after")
	for name, c := range map[string]struct {
		asks   accountImportRequest
		tenant string // the same as a tenant sends it, "" for what none can
	}{
		"a Codex login": {accountImportRequest{Provider: accounts.ProviderCodex, Codex: &codexAfter}, fmt.Sprintf(
			`{"provider":"codex","accountId":%q,"targetAccountId":%q,"label":"work","tokens":{"accessToken":%q,"refreshToken":"after-refresh","idToken":%q,"accountID":%q}}`,
			owner, owner, tokenAfter.AccessToken, tokenAfter.IDToken, tokenAfter.AccountID)},
		"an API key": {accountImportRequest{Provider: accounts.ProviderCodex, Codex: &keyAfter}, `{"provider":"openai-apikey","label":"work","apiKey":"sk-after"}`},
		"a Claude login": {accountImportRequest{Provider: accounts.ProviderClaude, Claude: &claudeAccountImport{Name: "work", Credential: claude("after")}},
			`{"provider":"claude","label":"work","claudeAiOauth":{"accessToken":"after-access","refreshToken":"after-refresh"}}`},
		"a Kimi login":                   {accountImportRequest{Provider: accounts.ProviderKimi, Kimi: &kimiAccountImport{Label: "work", Credential: kimi("after")}}, ""},
		"a Kimi login that is taken out": {accountImportRequest{Provider: accounts.ProviderKimi, Kimi: &kimiAccountImport{Label: "work", Remove: true}}, ""},
	} {
		for _, door := range []string{"an administrator's", "a tenant's"} {
			if door == "a tenant's" && c.tenant == "" {
				continue
			}
			server, codexStore, claudeStore, kimiStore, want := publicationFailingAccountServer(t)
			_, err := kimiStore.SaveManagedCredential("work", kimi("before"))
			if err := errors.Join(err, codexStore.SaveStored(codexBefore), codexStore.SaveStored(keyBefore), claudeStore.ImportProfileCredential("work", claude("before"))); err != nil {
				t.Fatal(err)
			}
			if door == "a tenant's" {
				if response := serveTenantAccountUpload(&server, c.tenant); response.Code != http.StatusInternalServerError {
					t.Errorf("%s by %s door: %d %s", name, door, response.Code, response.Body)
				}
			} else if _, err := server.installImportedAccount(t.Context(), c.asks); !errors.Is(err, want) {
				t.Errorf("%s by %s door: error = %v, want publication failure", name, door, err)
			}
			codexNow, _, _ := codexStore.FindStored(owner)
			keyNow, _, _ := codexStore.FindStored(keyBefore.Email)
			if codexNow.Auth.Tokens == nil || codexNow.Auth.Tokens.RefreshToken != codexBefore.Auth.Tokens.RefreshToken || keyNow.Auth.OpenAIAPIKey != "sk-before" {
				t.Errorf("%s by %s door: the Codex accounts changed", name, door)
			}
			profile, _ := claudeStore.FindProfile("work")
			if now, err := claudeStore.ReadCredential(t.Context(), filepath.Join(claudeStore.InstancesDir(), profile.Dir)); err != nil || now == nil || now.RefreshToken != "before-refresh" {
				t.Errorf("%s by %s door: the Claude account changed (err %v)", name, door, err)
			}
			if now, ok, err := kimiStore.ReadManagedCredential("work", time.Now()); err != nil || !ok || now.RefreshToken != "before-refresh" {
				t.Errorf("%s by %s door: the Kimi account changed (err %v)", name, door, err)
			}
		}
	}
	// A repair of an account that the login is not for is refused before anybody is told.
	server, _, _, _, _ := publicationFailingAccountServer(t)
	server.AccountRef.publishGenerationForTest = func(string) error { t.Error("a refused repair was told to every worker"); return nil }
	if response := serveTenantAccountUpload(&server, `{"provider":"openai-apikey","label":"work","apiKey":"sk-after","targetAccountID":"apikey:openai-apikey:other"}`); response.Code != http.StatusConflict {
		t.Errorf("a repair of another account: %d %s", response.Code, response.Body)
	}
}

func TestMutationStageErrorReconcilesDurablePartialOutcome(t *testing.T) {
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	oldAccount := accounts.StoredCodexAccount{
		Email: "apikey:old", Provider: accounts.ProviderCodex,
		Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-old"},
	}
	if err := store.SaveStored(oldAccount); err != nil {
		t.Fatal(err)
	}
	initial, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	ref := NewAccountRef(store, initial, nil)
	ref.claudeStore = agentclaude.Store{Dir: filepath.Join(t.TempDir(), "claude")}
	ref.usageStatusAt = time.Now()
	schedulerRef := selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{{
		AccountID: oldAccount.Email, Provider: accounts.ProviderCodex,
		Headroom: 0.9, ShortHeadroom: 0.9,
	}}))
	server := Server{
		AccountRef: ref, SchedulerRef: schedulerRef,
		ScoreAccounts: func(_ context.Context, available []accounts.Account) ([]selectacct.Score, int) {
			scores := make([]selectacct.Score, 0, len(available))
			for _, account := range available {
				scores = append(scores, selectacct.Score{
					AccountID: account.ID, Provider: account.Provider,
					Headroom: 0.37, ShortHeadroom: 0.37, Fresh: true,
				})
			}
			return scores, len(scores)
		},
	}
	newAccount := accounts.StoredCodexAccount{
		Email: "apikey:new", Provider: accounts.ProviderCodex,
		Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-new"},
	}
	want := errors.New("forced error after durable credential write")
	_, err = server.installAccountMutation(t.Context(), func() (string, func() error, error) {
		return newAccount.Email, func() error {
			if err := store.SaveStored(newAccount); err != nil {
				return err
			}
			return want
		}, nil
	})
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want original mutation failure", err)
	}
	if _, ok, findErr := store.FindStored(newAccount.Email); findErr != nil || !ok {
		t.Fatalf("durable partial account = found:%v err:%v", ok, findErr)
	}
	loaded := ref.All()
	if len(loaded) != 2 {
		t.Fatalf("live accounts = %d, want durable old+new outcome: %+v", len(loaded), loaded)
	}
	if got := schedulerRef.Get().ScoreFor(accounts.ProviderCodex, newAccount.Email); got.Headroom != 0.37 {
		t.Fatalf("new durable account scheduler score = %v, want reconciled 0.37", got.Headroom)
	}
	if !ref.usageStatusAt.IsZero() {
		t.Fatal("mutation-stage failure left the usage-status cache valid")
	}
}

func TestClaudeMidMutationFailureDropsStaleLiveRoute(t *testing.T) {
	root := t.TempDir()
	codexStore := accounts.CodexStore{Dir: filepath.Join(root, "codex", "accounts")}
	claudeStore := agentclaude.Store{Dir: filepath.Join(root, ".subrouter", "codex")}
	before := agentclaude.CredentialInfo{AccessToken: "before-access", RefreshToken: "before-refresh"}
	if err := claudeStore.ImportProfileCredential("work", before); err != nil {
		t.Fatal(err)
	}
	initial, err := claudeStore.ListAccounts(t.Context())
	if err != nil || len(initial) != 1 {
		t.Fatalf("initial Claude accounts = %d, err = %v", len(initial), err)
	}
	ref := NewAccountRef(codexStore, initial, nil)
	ref.claudeStore = claudeStore
	ref.usageStatusAt = time.Now()

	// After validation/capacity and generation publication, put something in the
	// way of the registry's copy. So the import fails after its credential-file
	// write but before registry publication.
	ref.publishGenerationForTest = func(storeDir string) error {
		if err := advanceAccountDiskGeneration(storeDir); err != nil {
			return err
		}
		last := claudeStore.ProfilesPath() + ".last"
		return errors.Join(os.Remove(last), os.MkdirAll(filepath.Join(last, "in the way"), 0o700))
	}
	after := agentclaude.CredentialInfo{AccessToken: "after-access", RefreshToken: "after-refresh"}
	server := Server{AccountRef: ref}
	_, err = server.installImportedAccount(t.Context(), accountImportRequest{
		Provider: accounts.ProviderClaude,
		Claude:   &claudeAccountImport{Name: "work", Credential: after},
	})
	if err == nil {
		t.Fatal("forced Claude registry failure succeeded")
	}
	wroteCredential := false
	walkErr := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Name() != ".credentials.json" || entry.IsDir() {
			return nil
		}
		body, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if strings.Contains(string(body), after.RefreshToken) {
			wroteCredential = true
		}
		return nil
	})
	if walkErr != nil {
		t.Fatal(walkErr)
	}
	if !wroteCredential {
		t.Fatal("fixture did not reach the forced mid-mutation credential write")
	}
	if loaded := ref.All(); len(loaded) != 1 || loaded[0].Token != after.AccessToken {
		t.Fatalf("live state after partial mutation: %+v, want the credential on disk", loaded)
	}
	if !ref.usageStatusAt.IsZero() {
		t.Fatal("Claude partial mutation left the usage-status cache valid")
	}
}

func TestInstallAccountMutationAcceptsCommittedClaudeImportOnlyAfterExactReload(t *testing.T) {
	root := t.TempDir()
	store := accounts.CodexStore{Dir: filepath.Join(root, "accounts")}
	ref := NewAccountRef(store, nil, nil)
	ref.claudeStore = agentclaude.Store{Dir: filepath.Join(root, "claude")}
	server := Server{AccountRef: ref}
	committedErr := fmt.Errorf("%w: injected directory sync failure", agentclaude.ErrProfileRegistryWriteCommitted)

	installed, err := server.installAccountMutation(t.Context(), func() (string, func() error, error) {
		return "work", func() error {
			if err := ref.claudeStore.ImportProfileCredential("work", agentclaude.CredentialInfo{
				AccessToken: "access", RefreshToken: "refresh",
			}); err != nil {
				return err
			}
			return committedErr
		}, nil
	})
	if err != nil || installed != "work" {
		t.Fatalf("committed Claude import = installed %q, err %v", installed, err)
	}
	loaded := ref.All()
	if len(loaded) != 1 || loaded[0].ID != "work" || loaded[0].Token != "access" {
		t.Fatalf("committed Claude import snapshot = %+v", loaded)
	}

	_, err = server.installAccountMutation(t.Context(), func() (string, func() error, error) {
		return "missing", func() error { return committedErr }, nil
	})
	if !errors.Is(err, agentclaude.ErrProfileRegistryWriteCommitted) {
		t.Fatalf("unverified committed mutation error = %v", err)
	}
}

func TestAccountMutationReleasesTransactionBeforeUsageCacheInvalidation(t *testing.T) {
	root := t.TempDir()
	store := accounts.CodexStore{Dir: filepath.Join(root, "accounts")}
	ref := NewAccountRef(store, nil, http.DefaultClient)
	ref.claudeStore = agentclaude.Store{Dir: filepath.Join(root, "claude")}
	source := &transactionLockingOAuthSource{
		storeDir: store.StoreDir(),
		entered:  make(chan struct{}),
		account: accounts.Account{
			ID: "kimi-subscription:work", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth,
		},
	}
	ref.oauthSources = []OAuthAccountSource{source}
	server := Server{AccountRef: ref}
	mutationHoldingLock := make(chan struct{})
	allowMutation := make(chan struct{})
	mutationDone := make(chan error, 1)
	go func() {
		_, err := server.installAccountMutation(t.Context(), func() (string, func() error, error) {
			return "test", func() error {
				close(mutationHoldingLock)
				<-allowMutation
				return nil
			}, nil
		})
		mutationDone <- err
	}()
	select {
	case <-mutationHoldingLock:
	case <-time.After(2 * time.Second):
		t.Fatal("mutation did not acquire the account transaction lock")
	}
	usageDone := make(chan []AccountUsageStatus, 1)
	go func() { usageDone <- ref.UsageStatuses(t.Context()) }()
	select {
	case <-source.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("usage sweep did not reach transaction-locking refresh")
	}
	close(allowMutation)
	select {
	case err := <-mutationDone:
		if err != nil {
			t.Fatalf("mutation failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("mutation deadlocked invalidating usage cache while holding the account transaction lock")
	}
	select {
	case statuses := <-usageDone:
		if len(statuses) != 1 || !statuses[0].AuthValid {
			t.Fatalf("usage statuses = %+v", statuses)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("usage sweep did not finish after transaction release")
	}
}

func serveTenantAccountUpload(server *Server, body string) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/_subrouter/accounts", strings.NewReader(body))
	handleTenantAccountUpload(server, response, request)
	return response
}

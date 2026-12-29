package accounts

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestStoredAccountLockSerializesAcrossProcesses(t *testing.T) {
	if os.Getenv("SUBROUTER_ACCOUNT_LOCK_HELPER") == "1" {
		store := CodexStore{Dir: os.Getenv("SUBROUTER_ACCOUNT_LOCK_ROOT")}
		if err := os.WriteFile(os.Getenv("SUBROUTER_ACCOUNT_LOCK_READY"), []byte("ready"), 0o600); err != nil {
			os.Exit(2)
		}
		if err := store.SaveStored(StoredCodexAccount{
			Email: "cross-process@example.com",
			Auth:  CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "replacement"},
		}); err != nil {
			os.Exit(3)
		}
		os.Exit(0)
	}

	store := CodexStore{Dir: t.TempDir()}
	ready := filepath.Join(t.TempDir(), "ready")
	lock, err := store.lockStoredAccount("cross-process@example.com")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestStoredAccountLockSerializesAcrossProcesses$")
	cmd.Env = append(os.Environ(),
		"SUBROUTER_ACCOUNT_LOCK_HELPER=1",
		"SUBROUTER_ACCOUNT_LOCK_ROOT="+store.Dir,
		"SUBROUTER_ACCOUNT_LOCK_READY="+ready,
	)
	if err := cmd.Start(); err != nil {
		_ = lock.Close()
		t.Fatal(err)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = lock.Close()
			_ = cmd.Process.Kill()
			t.Fatal("helper did not reach the cross-process account lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-waitCh:
		_ = lock.Close()
		t.Fatalf("helper bypassed held cross-process account lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-waitCh; err != nil {
		t.Fatal(err)
	}
	account, found, err := store.findStoredExact("cross-process@example.com")
	if err != nil || !found || account.Auth.OpenAIAPIKey != "replacement" {
		t.Fatalf("serialized cross-process replacement = %+v, found %v, err %v", account, found, err)
	}
}

func TestReplaceStoredOAuthWithIsolatedRejectsDifferentAccountID(t *testing.T) {
	store := CodexStore{Dir: t.TempDir()}
	const email = "owner@example.com"
	stored := StoredCodexAccount{
		Email:    email,
		Provider: ProviderCodex,
		Auth: CodexAuthFile{AuthMode: "chatgpt", Tokens: &CodexTokens{
			AccessToken: "old-access", RefreshToken: "old-refresh",
			IDToken: testJWT(email, time.Now().Add(time.Hour)), AccountID: "workspace-a",
		}},
	}
	if err := store.SaveStored(stored); err != nil {
		t.Fatal(err)
	}
	incoming := CodexAuthFile{AuthMode: "chatgpt", Tokens: &CodexTokens{
		AccessToken: "new-access", RefreshToken: "new-refresh",
		IDToken: testJWT(email, time.Now().Add(time.Hour)), AccountID: "workspace-b",
	}}
	if err := store.ReplaceStoredOAuthWithIsolated(context.Background(), email, incoming); err == nil {
		t.Fatal("different account ID was accepted for the same login email")
	}
	after, found, err := store.findStoredExact(email)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("stored account disappeared after rejected replacement")
	}
	if after.Auth.Tokens.AccessToken != "old-access" || after.Auth.Tokens.AccountID != "workspace-a" {
		t.Fatalf("rejected replacement mutated stored credential: %+v", after.Auth.Tokens)
	}
}

func TestReplaceStoredOAuthWithIsolatedRejectsMissingAccountID(t *testing.T) {
	store := CodexStore{Dir: t.TempDir()}
	const email = "owner@example.com"
	stored := StoredCodexAccount{
		Email: email, Provider: ProviderCodex,
		Auth: CodexAuthFile{AuthMode: "chatgpt", Tokens: &CodexTokens{
			AccessToken: "old-access", RefreshToken: "old-refresh",
			IDToken: testJWT(email, time.Now().Add(time.Hour)), AccountID: "workspace-a",
		}},
	}
	if err := store.SaveStored(stored); err != nil {
		t.Fatal(err)
	}
	incoming := CodexAuthFile{AuthMode: "chatgpt", Tokens: &CodexTokens{
		AccessToken: "new-access", RefreshToken: "new-refresh",
		IDToken: testJWT(email, time.Now().Add(time.Hour)),
	}}
	if err := store.ReplaceStoredOAuthWithIsolated(context.Background(), email, incoming); err == nil {
		t.Fatal("missing account ID was accepted for an account with a stored workspace identity")
	}
	after, found, err := store.findStoredExact(email)
	if err != nil || !found {
		t.Fatalf("stored account lookup: found=%v err=%v", found, err)
	}
	if after.Auth.Tokens.AccessToken != "old-access" || after.Auth.Tokens.AccountID != "workspace-a" {
		t.Fatalf("rejected replacement mutated stored credential: %+v", after.Auth.Tokens)
	}
}

func TestReplaceStoredOAuthWithIsolatedRejectsUnprovenLegacyOwner(t *testing.T) {
	store := CodexStore{Dir: t.TempDir()}
	const email = "owner@example.com"
	if err := store.SaveStored(StoredCodexAccount{
		Email: email, Provider: ProviderCodex,
		Auth: CodexAuthFile{AuthMode: "chatgpt", Tokens: &CodexTokens{
			AccessToken: "old-access", RefreshToken: "old-refresh",
			IDToken: testJWT(email, time.Now().Add(time.Hour)),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	incoming := CodexAuthFile{AuthMode: "chatgpt", Tokens: &CodexTokens{
		AccessToken: "new-access", RefreshToken: "new-refresh",
		IDToken: testJWT(email, time.Now().Add(time.Hour)), AccountID: "workspace-a",
	}}
	if err := store.ReplaceStoredOAuthWithIsolated(context.Background(), email, incoming); err == nil {
		t.Fatal("repair adopted an unproven legacy owner")
	}
	after, found, err := store.findStoredExact(email)
	if err != nil || !found {
		t.Fatalf("stored account lookup: found=%v err=%v", found, err)
	}
	if after.Auth.Tokens.AccessToken != "old-access" || after.Auth.Tokens.AccountID != "" {
		t.Fatalf("rejected replacement changed the record: %+v", after.Auth.Tokens)
	}
}

// a_b never overwrites the login of a+b, which has the same file name, and no
// name makes a hidden file.
func TestCodexStoreRejectsDistinctIdentifiersWithSameStorageKey(t *testing.T) {
	store := CodexStore{Dir: t.TempDir()}
	save := func(name, key string) error {
		return store.SaveStored(StoredCodexAccount{Email: name, Provider: ProviderCodex, Auth: CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: key}})
	}
	if err := save("a+b@example.com", "sk-first"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a_b@example.com", ".hidden@example.com"} {
		if err := save(name, "sk-second"); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	stored, err := store.ListStored()
	if err != nil || len(stored) != 1 || stored[0].Email != "a+b@example.com" || stored[0].Auth.OpenAIAPIKey != "sk-first" {
		t.Fatalf("the store holds %+v (%v), want the first one alone", stored, err)
	}
}

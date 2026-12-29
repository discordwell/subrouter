package proxy

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// stagedCodexLogin is a login that OpenAI has just renewed for this machine and that no account has yet.
func stagedCodexLogin(t *testing.T) (accounts.CodexStore, pendingCodexAttestation) {
	t.Helper()
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	renewed := proxyStoredOAuthAccount("owner@example.com", "server", time.Now().Add(time.Hour))
	renewed.OAuthCredentialOrigin = accounts.CodexOAuthOriginServerAttested
	pending := pendingCodexAttestation{Version: pendingCodexAttestationVersion, AccountID: "owner@example.com", OAuthIdentity: "owner@example.com", Account: renewed}
	if err := writePendingCodexAttestation(store.StoreDir(), pending); err != nil {
		t.Fatal(err)
	}
	return store, pending
}

// The token that came with a login is spent once OpenAI has renewed it. When the account cannot be saved then, the renewed
// one is kept, and the next start of the daemon saves it.
func TestTenantCodexAttestationRecoversRotatedCredentialAfterCanonicalSaveFailure(t *testing.T) {
	store, pending := stagedCodexLogin(t)
	if err := os.WriteFile(store.Dir, nil, 0o600); err != nil { // where the accounts' folder belongs
		t.Fatal(err)
	}
	if err := promotePendingCodexAttestation(store, pending, nil); err == nil {
		t.Fatal("the account was saved")
	}
	if err := os.Remove(store.Dir); err != nil {
		t.Fatal(err)
	}
	ref, err := OpenAccountRef(store, agentclaude.Store{Dir: t.TempDir()}, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	stored, found, err := store.FindStored("owner@example.com")
	if err != nil || !found || stored.Auth.Tokens == nil || stored.Auth.Tokens.RefreshToken != pending.Account.Auth.Tokens.RefreshToken || len(ref.All()) != 1 {
		t.Fatalf("after the restart: %+v, found %v, %v; the daemon holds %d accounts", stored, found, err, len(ref.All()))
	}
	if left, _ := os.ReadDir(pendingCodexAttestationDir(store.StoreDir())); len(left) != 0 {
		t.Errorf("the login is still on its way: %v", left)
	}
}

// Whoever sends that login again gets the renewed one saved, since the token that they have is spent. Somebody else's login
// under the same name does not finish the transfer.
// Nothing else of this package looks for an account by an address that no account has (CodexStore.FindStored).
func TestPendingCodexAttestationCannotCrossOAuthIdentity(t *testing.T) {
	store, pending := stagedCodexLogin(t)
	openAI := &http.Client{Transport: proxyRoundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("OpenAI was asked to renew the login that was sent")
		return nil, errors.New("not here")
	})}
	sends := func(who string) error {
		login := proxyStoredOAuthAccount(who, "submitted", time.Now().Add(time.Hour))
		login.Email = "owner@example.com"
		return attestAndSaveTenantCodexOAuth(t.Context(), openAI, store, login, nil)
	}
	err := sends("attacker@example.com")
	if _, found, _ := store.FindStored("owner@example.com"); err == nil || found {
		t.Fatalf("somebody else sent a login: %v, and the account is there: %v", err, found)
	}
	err = sends("owner@example.com")
	if stored, found, _ := store.FindStored("owner@example.com"); err != nil || !found || stored.Auth.Tokens.RefreshToken != pending.Account.Auth.Tokens.RefreshToken {
		t.Fatalf("the owner sent it again: %v, and the account is there: %v", err, found)
	}
}

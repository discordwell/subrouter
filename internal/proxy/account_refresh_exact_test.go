package proxy

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// A Codex account's refresh finds its record by the stored key it was loaded
// under, and only that key (PATCHES §136). It looked the key up with
// FindStored, whose substring fallback answers a missing key with any one
// record whose key contains it: once a@example.com was removed from the store,
// and before the daemon reloaded its list, a refresh of a@example.com came
// back as data@example.com, with that account's token, and a request bound for
// the removed account was served by another one.
func TestRefreshOfARemovedCodexRecordNeverReturnsAnotherRecord(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	const removed, other = "a@example.com", "data@example.com"
	store := accounts.CodexStore{Dir: t.TempDir(), DisableActiveAuthSync: true}
	for _, stored := range []accounts.StoredCodexAccount{
		proxyStoredOAuthAccount(removed, "removed", time.Now().Add(8*24*time.Hour)),
		proxyStoredOAuthAccount(other, "other", time.Now().Add(8*24*time.Hour)),
	} {
		if err := store.SaveStored(stored); err != nil {
			t.Fatal(err)
		}
	}
	pool := storedPoolAccounts(t, store)
	var removedAccount, otherAccount accounts.Account
	for _, account := range pool {
		switch account.ID {
		case removed:
			removedAccount = account
		case other:
			otherAccount = account
		}
	}
	if removedAccount.ID == "" || otherAccount.ID == "" {
		t.Fatalf("pool = %+v, want both records", pool)
	}
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("unexpected request " + req.URL.String())
	})}
	ref := NewAccountRef(store, pool, client)
	if _, ok, err := store.RemoveStoredKey(removed); err != nil || !ok {
		t.Fatalf("remove %s: ok=%v err=%v", removed, ok, err)
	}

	got, err := ref.Refresh(t.Context(), removedAccount)
	if got.ID == other || got.Token == otherAccount.Token {
		t.Fatalf("the refresh of removed %s came back as %s (err %v)", removed, got.ID, err)
	}
	if got.ID != removed {
		t.Fatalf("refresh returned account %q, want %q or an error (err %v)", got.ID, removed, err)
	}
}

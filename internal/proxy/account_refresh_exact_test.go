package proxy

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// removedCodexRecord returns the store and the loaded list of a daemon that
// has not yet noticed that a@example.com is gone, while the key of
// data@example.com, which is still there, contains the removed one.
func removedCodexRecord(t *testing.T) (store accounts.CodexStore, removed, other accounts.Account) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	store = accounts.CodexStore{Dir: t.TempDir(), DisableActiveAuthSync: true}
	for _, name := range []string{"a", "data"} {
		if err := store.SaveStored(proxyStoredOAuthAccount(name+"@example.com", name, time.Now().Add(8*24*time.Hour))); err != nil {
			t.Fatal(err)
		}
	}
	pool := storedPoolAccounts(t, store)
	if len(pool) != 2 || pool[0].ID != "a@example.com" {
		t.Fatalf("pool = %+v, want both records, a@example.com first", pool)
	}
	if _, ok, err := store.RemoveStoredKey(pool[0].ID); err != nil || !ok {
		t.Fatalf("remove %s: ok=%v err=%v", pool[0].ID, ok, err)
	}
	return store, pool[0], pool[1]
}

// A Codex account's refresh finds its record by the stored key it was loaded
// under, and only that key (PATCHES §136). It looked the key up with
// FindStored, whose substring fallback answers a missing key with any one
// record whose key contains it: once a@example.com was removed from the store,
// and before the daemon reloaded its list, a refresh of a@example.com came
// back as data@example.com, with that account's token, and a request bound for
// the removed account was served by another one.
func TestRefreshOfARemovedCodexRecordNeverReturnsAnotherRecord(t *testing.T) {
	store, removed, other := removedCodexRecord(t)
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("unexpected request " + req.URL.String())
	})}
	got, err := NewAccountRef(store, []accounts.Account{removed, other}, client).Refresh(t.Context(), removed)
	if got.ID != removed.ID || got.Token == other.Token {
		t.Fatalf("the refresh of removed %s came back as %s (err %v)", removed.ID, got.ID, err)
	}
}

// A usage read finds the record to renew after a token_expired 401 by that key
// alone too (PATCHES §136). Before, the read of the removed a@example.com read
// the meters of data@example.com with its token, and recorded them as the
// removed account's.
func TestUsageReadOfARemovedCodexRecordNeverReadsAnotherRecord(t *testing.T) {
	store, removed, other := removedCodexRecord(t)
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		answer := httptest.NewRecorder()
		if req.Header.Get("Authorization") == "Bearer "+removed.Token {
			answer.WriteHeader(http.StatusUnauthorized)
			answer.WriteString(codexTokenExpiredBody)
		} else {
			t.Errorf("the read of the removed account sent another token to %s", req.URL)
			answer.WriteString(codexRenewedProUsageBody)
		}
		return answer.Result(), nil
	})}
	details, _, _, err := NewAccountRef(store, []accounts.Account{removed, other}, client).fetchCodexUsageDetails(t.Context(), client, removed)
	if len(details.Windows) > 0 || !accounts.CodexAccessTokenRejectedAsExpired(err) {
		t.Fatalf("the usage read of the removed account = %+v, %v, want no meters and its own token_expired refusal", details.Windows, err)
	}
}

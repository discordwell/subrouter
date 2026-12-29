package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// A Codex account has been taken out and the daemon has not noticed yet. The name of another one contains its name, and a search by a
// part of the name found that one: turns for the account that was gone were served by it, and its meters were shown as the other's
// (PATCHES §136). A renewal and a reading of the usage find the account itself or none.
func TestARemovedCodexAccountIsNeverAnotherOne(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	store := accounts.CodexStore{Dir: t.TempDir(), DisableActiveAuthSync: true}
	for _, name := range []string{"a", "data"} {
		if err := store.SaveStored(proxyStoredOAuthAccount(name+"@example.com", name, time.Now().Add(8*24*time.Hour))); err != nil {
			t.Fatal(err)
		}
	}
	pool := storedPoolAccounts(t, store)
	removed, other := pool[0], pool[1]
	if _, ok, err := store.RemoveStoredKey(removed.ID); removed.ID != "a@example.com" || err != nil || !ok {
		t.Fatalf("remove %s: %v, %v", removed.ID, ok, err)
	}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		answer := httptest.NewRecorder()
		if r.Header.Get("Authorization") != "Bearer "+removed.Token {
			t.Errorf("another token went to %s", r.URL)
			answer.WriteString(codexRenewedProUsageBody)
			return answer.Result(), nil
		}
		answer.WriteHeader(http.StatusUnauthorized)
		answer.WriteString(codexTokenExpiredBody)
		return answer.Result(), nil
	})}
	ref := NewAccountRef(store, pool, client)
	if got, err := ref.Refresh(t.Context(), removed); got.ID != removed.ID || got.Token == other.Token {
		t.Errorf("renewed, it is %s (%v)", got.ID, err)
	}
	if details, _, _, err := ref.fetchCodexUsageDetails(t.Context(), client, removed); len(details.Windows) > 0 || !accounts.CodexAccessTokenRejectedAsExpired(err) {
		t.Errorf("read, it has %+v, %v; want no meters and its own refusal", details.Windows, err)
	}
}

package proxy

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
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

// A usage read finds the record to renew after a token_expired 401 by the
// stored key the account was loaded under, and only that key (PATCHES §136).
// It used FindStored, as Refresh did: once a@example.com was removed, and
// before the daemon reloaded its list, the read of a@example.com fell back to
// data@example.com, read that account's meters with its token, and recorded
// them as the removed account's.
func TestUsageReadOfARemovedCodexRecordNeverReadsAnotherRecord(t *testing.T) {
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
	var mu sync.Mutex
	var otherTokenSent, unexpected []string
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		respond := func(status int, body string) (*http.Response, error) {
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		}
		mu.Lock()
		defer mu.Unlock()
		token := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		if req.URL.Host == "chatgpt.com" && req.URL.Path == "/backend-api/wham/usage" {
			switch token {
			case removedAccount.Token:
				return respond(http.StatusUnauthorized, codexTokenExpiredBody)
			case otherAccount.Token:
				otherTokenSent = append(otherTokenSent, req.URL.String())
				return respond(http.StatusOK, codexRenewedProUsageBody)
			}
		}
		unexpected = append(unexpected, req.Method+" "+req.URL.String())
		return respond(http.StatusNotFound, "")
	})}
	ref := NewAccountRef(store, pool, client)
	if _, ok, err := store.RemoveStoredKey(removed); err != nil || !ok {
		t.Fatalf("remove %s: ok=%v err=%v", removed, ok, err)
	}

	details, _, err := ref.fetchCodexUsageDetails(t.Context(), client, removedAccount)
	mu.Lock()
	defer mu.Unlock()
	if len(otherTokenSent) > 0 {
		t.Fatalf("the usage read of removed %s sent %s's token: %v", removed, other, otherTokenSent)
	}
	if len(details.Windows) > 0 {
		t.Fatalf("the usage read of removed %s returned meters %+v, want none", removed, details.Windows)
	}
	if !accounts.CodexAccessTokenRejectedAsExpired(err) {
		t.Fatalf("err = %v, want the read's own token_expired refusal", err)
	}
	if len(unexpected) > 0 {
		t.Fatalf("unexpected requests: %v", unexpected)
	}
}

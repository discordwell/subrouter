package proxy

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// isolatedCodexDaemon is one that takes only logins made for it, as serve's does, and counts what it asks OpenAI.
func isolatedCodexDaemon(t *testing.T, records ...accounts.StoredCodexAccount) (server Server, store accounts.CodexStore, asked *atomic.Int32) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	store, asked = accounts.CodexStore{Dir: t.TempDir(), DisableActiveAuthSync: true, RequireIsolatedOAuth: true}, &atomic.Int32{}
	for _, record := range records {
		if err := store.SaveStored(record); err != nil {
			t.Fatal(err)
		}
	}
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		asked.Add(1)
		return usageOKResponse(), nil
	})}
	return Server{AccountRef: NewAccountRef(store, storedPoolAccounts(t, store), client)}, store, asked
}

// `sr switch` gives a login to Codex itself, and the daemon serves it no more. A reading that fails for a moment is bridged with the
// last good one, and this refusal passed for that: for a quarter of an hour sr status showed a healthy account that nobody could use
// (PATCHES §136). Also the reading after that one finds only what the first left behind.
func TestUsageStatusesNeverBackfillARecordTheIsolationGateRefuses(t *testing.T) {
	record := proxyStoredOAuthAccount("refused@example.com", "refused", time.Now().Add(8*24*time.Hour))
	server, store, asked := isolatedCodexDaemon(t, record)
	if row := server.usagePage(t, "")["refused@example.com"]; row.Error != "" || len(row.Windows) == 0 {
		t.Fatalf("while it is served the page has %+v", row)
	}
	record.OAuthCredentialOrigin = accounts.CodexOAuthOriginInteractiveImport
	if err := store.SaveStored(record); err != nil {
		t.Fatal(err)
	}
	before := asked.Load()
	for _, reading := range []string{"the first reading", "the second"} {
		server.AccountRef.InvalidateUsageStatusCache()
		if row := server.usagePage(t, "")["refused@example.com"]; row.Error == "" || row.AuthValid || len(row.Windows) != 0 || asked.Load() != before {
			t.Errorf("%s after that has %+v, and OpenAI was asked %d times", reading, row, asked.Load()-before)
		}
	}
}

// sr status shows of each Codex record whether the daemon serves it and why not. Two records of one login carry the workspace that
// tells them apart, and one alone keeps its bare name.
func TestUsageStatusSaysWhichCodexRecordsItServes(t *testing.T) {
	record := func(key, address, workspace string, origin accounts.CodexOAuthCredentialOrigin) accounts.StoredCodexAccount {
		stored := proxyStoredOAuthAccount(address, workspace, time.Now().Add(8*24*time.Hour))
		stored.Email, stored.OAuthCredentialOrigin, stored.Auth.Tokens.AccountID = key, origin, workspace
		return stored
	}
	server, _, _ := isolatedCodexDaemon(t,
		record("alice#1", "alice@example.com", "1111aaaa-0000-4000-8000-000000000001", accounts.CodexOAuthOriginIsolatedServerLogin),
		record("alice#2", "alice@example.com", "2222bbbb-0000-4000-8000-000000000002", ""),
		record("bob@example.com", "bob@example.com", "bob", accounts.CodexOAuthOriginInteractiveImport),
		accounts.StoredCodexAccount{Email: "apikey:work", Auth: accounts.CodexAuthFile{OpenAIAPIKey: "sk-made-up"}})
	rows := server.usagePage(t, "")
	for id, want := range map[string]struct {
		label   string
		serving bool
		why     accounts.CodexServingRefusal
	}{
		"alice#1":         {"alice@example.com (workspace 1111aaaa)", true, ""},
		"alice#2":         {"alice@example.com (workspace 2222bbbb)", false, "legacy"},
		"bob@example.com": {"bob@example.com", false, "personal-login"},
		"apikey:work":     {"apikey:work", true, ""},
	} {
		if row := rows[id]; row.Label != want.label || row.Serving == nil || *row.Serving != want.serving || row.NotServingReason != want.why {
			t.Errorf("%s: %q, served %v, since %q; want %+v", id, row.Label, row.Serving, row.NotServingReason, want)
		}
	}
	if len(rows) != 4 {
		t.Errorf("the page has %d rows", len(rows))
	}
}

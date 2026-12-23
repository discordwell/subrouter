package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// The usage-status sweep backfills a row whose live read failed for a moment
// with the account's last good reading, error cleared. A refusal by the Codex
// store's isolation gate is not such a moment: it reads in words no auth
// marker matches, so the sweep restored the reading the record had while it
// served, and for up to usageStatusLastGoodTTL `sr status` showed an account
// the daemon refuses as healthy, with its old meters (PATCHES §136). The row
// says the refusal instead, as a dead login's row does.
func TestUsageStatusesNeverBackfillARecordTheIsolationGateRefuses(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	const email = "refused@example.com"
	store := accounts.CodexStore{Dir: t.TempDir(), DisableActiveAuthSync: true, RequireIsolatedOAuth: true}
	stored := proxyStoredOAuthAccount(email, "refused", time.Now().Add(8*24*time.Hour))
	if err := store.SaveStored(stored); err != nil {
		t.Fatal(err)
	}
	var usageReads atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		usageReads.Add(1)
		return usageOKResponse(), nil
	})}
	ref := NewAccountRef(store, storedPoolAccounts(t, store), client)

	first := ref.UsageStatuses(t.Context())
	if len(first) != 1 || first[0].Error != "" || len(first[0].Windows) == 0 {
		t.Fatalf("while the record serves its row should carry its meters, got %+v", first)
	}

	// `sr switch` exports the record to ~/.codex and stamps it an interactive
	// import, which the serving daemon refuses.
	stored.OAuthCredentialOrigin = accounts.CodexOAuthOriginInteractiveImport
	if err := store.SaveStored(stored); err != nil {
		t.Fatal(err)
	}
	readsBefore := usageReads.Load()
	// The first sweep after the refusal meets it at the store; the next meets
	// the dead mark that sweep left (terminalCredFailure). Neither backfills.
	for _, sweep := range []string{"the sweep that meets the refusal", "the sweep after it"} {
		ref.InvalidateUsageStatusCache()
		statuses := ref.UsageStatuses(t.Context())
		if usageReads.Load() != readsBefore {
			t.Fatalf("%s read the usage of a record its store refuses", sweep)
		}
		if len(statuses) != 1 {
			t.Fatalf("%s: statuses = %+v, want one row", sweep, statuses)
		}
		row := statuses[0]
		if row.Error == "" || row.AuthValid {
			t.Fatalf("%s: the refused record's row reads as healthy: error %q, auth valid %v, windows %+v",
				sweep, row.Error, row.AuthValid, row.Windows)
		}
		if len(row.Windows) != 0 {
			t.Fatalf("%s: the refused record's row was backfilled with the meters it had while it served: %+v", sweep, row.Windows)
		}
	}
}

// `sr status` shows what this page says of a Codex record: whether the daemon
// serves it, and why not. Two records of one login carry the workspace that
// tells them apart, and one alone keeps its bare name.
func TestUsageStatusSaysWhichCodexRecordsItServes(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	store := accounts.CodexStore{Dir: t.TempDir(), DisableActiveAuthSync: true, RequireIsolatedOAuth: true}
	save := func(key, email, workspace string, origin accounts.CodexOAuthCredentialOrigin) {
		t.Helper()
		stored := proxyStoredOAuthAccount(email, workspace, time.Now().Add(8*24*time.Hour))
		stored.Email, stored.OAuthCredentialOrigin, stored.Auth.Tokens.AccountID = key, origin, workspace
		if err := store.SaveStored(stored); err != nil {
			t.Fatal(err)
		}
	}
	first, second := "1111aaaa-0000-4000-8000-000000000001", "2222bbbb-0000-4000-8000-000000000002"
	save("alice#1", "alice@example.com", first, accounts.CodexOAuthOriginIsolatedServerLogin)
	save("alice#2", "alice@example.com", second, "")
	save("bob@example.com", "bob@example.com", "bob", accounts.CodexOAuthOriginInteractiveImport)
	if err := store.SaveStored(accounts.StoredCodexAccount{Email: "apikey:work", Auth: accounts.CodexAuthFile{OpenAIAPIKey: "sk-made-up"}}); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return usageOKResponse(), nil })}
	ref := NewAccountRef(store, storedPoolAccounts(t, store), client)
	rec := httptest.NewRecorder()
	Server{AccountRef: ref}.handleUsageStatus(rec, loopbackRequest(http.MethodGet, "/_subrouter/usage-status", ""))
	var rows []struct {
		ID      string `json:"id"`
		Label   string `json:"label"`
		Serving *bool  `json:"serving"`
		Why     string `json:"not_serving_reason"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil || len(rows) != 4 {
		t.Fatalf("%d rows, %v: %s", len(rows), err, rec.Body)
	}
	want := map[string]struct {
		label   string
		serving bool
		why     string
	}{
		"alice#1":         {"alice@example.com (workspace 1111aaaa)", true, ""},
		"alice#2":         {"alice@example.com (workspace 2222bbbb)", false, "legacy"},
		"bob@example.com": {"bob@example.com", false, "personal-login"},
		"apikey:work":     {"apikey:work", true, ""},
	}
	for _, row := range rows {
		if w := want[row.ID]; row.Label != w.label || row.Serving == nil || *row.Serving != w.serving || row.Why != w.why {
			t.Errorf("%s: label %q, serving %v, why %q; want %+v", row.ID, row.Label, row.Serving, row.Why, w)
		}
	}
}

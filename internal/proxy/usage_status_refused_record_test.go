package proxy

import (
	"net/http"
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
	ref.InvalidateUsageStatusCache()
	readsBefore := usageReads.Load()
	second := ref.UsageStatuses(t.Context())
	if usageReads.Load() != readsBefore {
		t.Fatal("the sweep read the usage of a record its store refuses")
	}
	if len(second) != 1 {
		t.Fatalf("statuses = %+v, want one row", second)
	}
	row := second[0]
	if row.Error == "" || row.AuthValid {
		t.Fatalf("the refused record's row reads as healthy: error %q, auth valid %v, windows %+v",
			row.Error, row.AuthValid, row.Windows)
	}
	if len(row.Windows) != 0 {
		t.Fatalf("the refused record's row was backfilled with the meters it had while it served: %+v", row.Windows)
	}
}

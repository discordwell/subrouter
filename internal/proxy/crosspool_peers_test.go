package proxy

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
)

// PATCHES §31, the deciding half: the pieces with no pre-§31 counterpart --
// the forced/transient classifier, N peers, the peers file. Each was watched
// failing by a named single-piece mutation rather than on origin/main, where
// the API does not exist.

// --- D4b: the ONE forced-vs-transient classifier ----------------------------

func TestClassifyAccountSwitchTable(t *testing.T) {
	transient := http.Header{}
	transient.Set(remotePoolTransientHeader, "1")
	refused := http.Header{}
	refused.Set(remotePoolTargetRefusedHeader, "at_cap")
	for _, tc := range []struct {
		row    int
		name   string
		e      accountSwitchEvidence
		kind   accountSwitchKind
		reason string
	}{
		{2, "a target refusal on any status", accountSwitchEvidence{PeerStatus: http.StatusOK, PeerHeader: refused}, switchForced, "at_cap"},
		{4, "one failed round trip is a blip", accountSwitchEvidence{PeerErr: errors.New("dial")}, switchTransient, "peer_unreachable"},
		{5, "502 + transient: refresh reached no verdict", accountSwitchEvidence{PeerStatus: http.StatusBadGateway, PeerHeader: transient}, switchTransient, "refresh_no_verdict"},
		{7, "429: the pool is spent", accountSwitchEvidence{PeerStatus: http.StatusTooManyRequests, PeerHeader: http.Header{}}, switchForced, "peer_declined"},
		{7, "503: the same, or it is leaving", accountSwitchEvidence{PeerStatus: http.StatusServiceUnavailable, PeerHeader: http.Header{}}, switchForced, "peer_declined"},
		{11, "evicted: a spent window", accountSwitchEvidence{Evicted: "exhausted"}, switchForced, "exhausted"},
		{11, "evicted: the holdout", accountSwitchEvidence{Evicted: "holdout"}, switchForced, "holdout"},
		{12, "a credential failure", accountSwitchEvidence{CredentialFailure: true, UsageLimited: true}, switchForced, "auth_invalid"},
		{13, "a spent window, as the upstream said", accountSwitchEvidence{Exhausted: true, UsageLimited: true}, switchForced, "exhausted"},
		{14, "overload is upstream-wide", accountSwitchEvidence{Overload: true}, switchTransient, "overload"},
		{15, "limited but not spent", accountSwitchEvidence{UsageLimited: true}, switchTransient, "rate_limited"},
		{16, "nothing about the account", accountSwitchEvidence{PeerStatus: http.StatusNoContent, PeerHeader: http.Header{}}, switchNone, ""},
		// R3 (D4b): the rows the table was missing.
		{17, "capacity eviction: shed the model twice running (§27)", accountSwitchEvidence{CapacityEvicted: true}, switchForced, "capacity_evicted"},
		{17, "an eviction outranks a capacity release", accountSwitchEvidence{Evicted: "exhausted", CapacityEvicted: true}, switchForced, "exhausted"},
	} {
		t.Run(fmt.Sprintf("row %d %s", tc.row, tc.name), func(t *testing.T) {
			got := classifyAccountSwitch(tc.e)
			if got.Kind != tc.kind || got.Reason != tc.reason {
				t.Fatalf("classifyAccountSwitch = %s/%q, want %s/%q", got.Kind, got.Reason, tc.kind, tc.reason)
			}
		})
	}
}

// --- D7: the box's own pick is the placement with zero peers -----------------

// --- D0: N peers --------------------------------------------------------------

// A peer whose usage fetch fails is retried once per remotePoolAdminTTL, not
// on every decision: otherwise a down peer charges every request the decision
// budget.
func TestAFailingPeerIsFetchedOncePerTTL(t *testing.T) {
	var hits int
	var mu sync.Mutex
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		http.Error(w, "down for maintenance", http.StatusInternalServerError)
	}))
	defer peer.Close()
	pool := boxOf(config.Box{Address: peer.URL})
	for i := 0; i < 5; i++ {
		if snapshot := pool.usageForDecision(time.Now().Add(250 * time.Millisecond)); len(snapshot.Body) != 0 {
			t.Fatalf("a failing peer produced a body: %q", snapshot.Body)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 1 {
		t.Fatalf("the failing usage endpoint was fetched %d times in one TTL, want 1", hits)
	}
}

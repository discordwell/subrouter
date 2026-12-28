package proxy

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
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
		{8, "a refresh with no verdict", accountSwitchEvidence{RefreshErr: fmt.Errorf("%w: blip", errRefreshTransient)}, switchTransient, "refresh_no_verdict"},
		{9, "a terminal refresh failure", accountSwitchEvidence{RefreshErr: errors.New("invalid_grant")}, switchForced, "auth_invalid"},
		{10, "the account is gone", accountSwitchEvidence{AccountGone: true}, switchForced, "unknown_account"},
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
		{18, "a credential read that got no answer (§28)", accountSwitchEvidence{RefreshErr: fmt.Errorf("read: %w", agentclaude.ErrCredentialUnchecked)}, switchTransient, "credential_unchecked"},
		{18, "the same, wrapped by the request path", accountSwitchEvidence{RefreshErr: fmt.Errorf("%w: %w", errRefreshTransient, agentclaude.ErrCredentialUnchecked)}, switchTransient, "credential_unchecked"},
		{18, "a silent credential store", accountSwitchEvidence{StoreSilent: true}, switchTransient, "credential_unchecked"},
		{18, "a store that refuses is a verdict", accountSwitchEvidence{RefreshErr: fmt.Errorf("read: %w", agentclaude.ErrCredentialUnavailable)}, switchForced, "auth_invalid"},
		{19, "rejected by a model-pool window alone: forced for that model", accountSwitchEvidence{PoolRejected: true, UsageLimited: true}, switchForced, "pool_exhausted"},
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

func twoPeerLaptop(t *testing.T, local []selectacct.Score, a, b *contractBox) *crossPoolLaptop {
	t.Helper()
	laptop := newCrossPoolLaptop(t, local, nil)
	laptop.server.RemotePeers = []*RemotePool{a.pool.WithName("boxa"), b.pool.WithName("boxb")}
	return laptop
}

func peerScore(id string, weekly float64, roll time.Duration) boxAccount {
	score := crossPoolClaudeScore(id, weekly, roll)
	score.ShortHeadroom = 1
	return boxAccount{Score: score}
}

// P7: one ranking over local and EVERY peer; a refusal on one peer excludes
// only that account and recomputes over the rest.
func TestTwoPeersOneRefusesRecomputesOverLocalAndTheOther(t *testing.T) {
	a := newContractBox(t, peerScore("a1", 1, 26*time.Hour))
	a.refuse["a1"] = "at_cap"
	b := newContractBox(t, peerScore("b1", 0.8, 30*time.Hour))
	laptop := twoPeerLaptop(t, []selectacct.Score{crossPoolClaudeScore("loc", 0.2, 150*time.Hour)}, a, b)

	status, servedBy := laptop.turn(t, "s1")
	if status != http.StatusOK || servedBy != "b1" {
		t.Fatalf("status %d served by %q; want b1 on the other peer after a1 refused", status, servedBy)
	}
	if got := targetsOf(a.seen()); len(got) != 1 || got[0] != "a1" {
		t.Fatalf("peer A targets %v, want [a1]", got)
	}
	if got := targetsOf(b.seen()); len(got) != 1 || got[0] != "b1" {
		t.Fatalf("peer B targets %v, want [b1]", got)
	}
	p, hold, ok := laptop.server.peerHold(session.ScopedSessionKey("claude", "s1"))
	if !ok || p != b.pool || hold.Account != "b1" || hold.Peer != "boxb" {
		t.Fatalf("hold = %+v on %v; want b1 on boxb", hold, p)
	}
}

// --- the one reader of Server.RemotePool --------------------------------------

// Every production path reaches the peer set through s.peers(); a new direct
// read of Server.RemotePool would silently serve the first peer only.
func TestNoProductionCodeReadsServerRemotePoolDirectly(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	direct := regexp.MustCompile(`\b(s|server|srv)\.RemotePool\b`)
	var offenders []string
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") || file == "remote_pool_peers.go" {
			continue
		}
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(body), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			if direct.MatchString(line) {
				offenders = append(offenders, fmt.Sprintf("%s:%d: %s", file, i+1, strings.TrimSpace(line)))
			}
		}
	}
	if len(offenders) > 0 {
		t.Fatalf("read Server.RemotePool directly instead of through s.peers():\n%s", strings.Join(offenders, "\n"))
	}
}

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
	pool := NewRemotePool(peer.URL, "", "")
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

package proxy

import (
	"fmt"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// A turn held on a peer reads the peer's usage body several times. Each read
// once decoded all of it again: 5% of a box's processor time (PATCHES §154.4).
func TestATurnDoesNotDecodeAPeersUsageAgain(t *testing.T) {
	var rows []verdictPeerAccount
	for i := range 25 {
		rows = append(rows, verdictPeerAccount{Score: crossPoolClaudeScore(fmt.Sprintf("p%d", i), 0.9, 30*time.Hour)})
	}
	peer := newVerdictPeer(t, accounts.ProviderClaude, rows...)
	pool := NewRemotePool("http://peer.invalid", "", "")
	snapshot := AdminSnapshot{Body: peer.usageBody(), At: time.Now()}
	claude := string(accounts.ProviderClaude)
	look := func() {
		if !pool.publishesVerdicts(snapshot, claude) {
			t.Fatal("calibration: the body carries no verdicts")
		}
		pool.cachedHoldVerdict(snapshot, claude, "p1")
		pool.cachedFableHeld(snapshot, "claude-opus", "p1")
		pool.cachedFableSpentOpusServes(snapshot, "p1")
	}
	look()
	if allocs := testing.AllocsPerRun(20, look); allocs > 100 {
		t.Fatalf("a held turn's reads of one usage body made %.0f allocations; want it decoded once", allocs)
	}
}

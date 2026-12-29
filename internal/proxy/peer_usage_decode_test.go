package proxy

import (
	"fmt"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
)

// Whoever reads the last page of a box once decoded all of it again: 5% of a box's processor
// time (PATCHES §154.4).
func TestAPageOfABoxIsDecodedOnce(t *testing.T) {
	var rows []verdictPeerAccount
	for i := range 25 {
		rows = append(rows, verdictPeerAccount{Score: crossPoolClaudeScore(fmt.Sprintf("p%d", i), 0.9, 30*time.Hour)})
	}
	peer := newVerdictPeer(t, accounts.ProviderClaude, rows...)
	pool := boxOf(config.Box{Address: "http://peer.invalid"})
	page := peer.usageBody()
	look := func() { _, _ = pool.decoded.rows(page) }
	look()
	if allocs := testing.AllocsPerRun(20, look); allocs > 10 {
		t.Fatalf("each read of one page made %.0f allocations; want it decoded once", allocs)
	}
}

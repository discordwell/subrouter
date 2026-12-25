package selectacct

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/budget"
)

// Whether a peer's account takes a new session is the PEER's own answer (PATCHES
// §31), read from its published verdict, never re-derived here from the numbers it
// published alongside. The 2026-09-27 incident was that re-derivation: usage-status
// never carried the box's live count, so an account that the box had at its cap
// looked open.
func TestPeerVerdictOverridesRederivedEligibility(t *testing.T) {
	now := time.Now()
	week := func(left float64, rolls time.Duration) *budget.Account {
		return &budget.Account{Meters: []budget.Meter{{Size: 1, Left: left, Window: budgetWeek, Refills: now.Add(rolls)}}}
	}
	steady := Score{AccountID: "steady", Provider: account.ProviderClaude, Headroom: 0.88, ShortHeadroom: 0.9, Fresh: true}
	pool := func(peer Score) Scheduler {
		return NewScheduler([]Score{steady, peer}).WithBudgets(map[string]*budget.Account{ScoreKey(account.ProviderClaude, "steady"): week(0.88, 152*time.Hour)})
	}
	// By its numbers the peer's account loses its week first.
	peer := Score{AccountID: "peer", Provider: account.ProviderClaude, Remote: true, Headroom: 0.4, ShortHeadroom: 1, Fresh: true, Budget: week(0.4, 16*time.Hour)}
	for _, c := range []struct {
		name    string
		verdict *NewSessionVerdict
		short   float64
		want    string
	}{
		{"open", &NewSessionVerdict{Eligible: true, Reason: VerdictEligible}, 1, "peer"},
		{"at its cap, however good the numbers look", &NewSessionVerdict{Reason: VerdictAtCap, AtCap: true, LiveSessions: 1, AllowedSessions: 1}, 1, "steady"},
		{"open, though its five hours look spent from here", &NewSessionVerdict{Eligible: true, Reason: VerdictEligible}, 0.02, "peer"},
	} {
		score := peer
		score.PeerVerdict, score.ShortHeadroom = c.verdict, c.short
		if got := pickID(t, pool(score), "steady", "peer"); got != c.want {
			t.Errorf("%s: picked %s, want %s", c.name, got, c.want)
		}
	}

	local := peer
	local.Remote, local.PeerVerdict = false, &NewSessionVerdict{Reason: VerdictAtCap, AtCap: true}
	s := NewScheduler([]Score{local}).WithBudgets(map[string]*budget.Account{ScoreKey(account.ProviderClaude, "peer"): local.Budget})
	if v := s.NewSessionVerdict(account.ProviderClaude, "peer", now); !v.Eligible {
		t.Errorf("an account of this daemon's own was judged by a peer's verdict: %+v", v)
	}
}

// This daemon's tables are keyed by its own accounts, and a peer's account carries
// what its owner counted.
func TestAPeersAccountKeepsWhatItsOwnerCounted(t *testing.T) {
	const id = "peer\x00box\x00a"
	peer := Score{AccountID: id, Provider: account.ProviderClaude, Remote: true, Headroom: 1, ShortHeadroom: 1, WeeklyHeadroom: 0.4, LiveSessions: 3,
		PeerVerdict: &NewSessionVerdict{Eligible: true, Reason: VerdictEligible, RefugeeCap: refugeeCapOf(2)}}
	s := NewScheduler(nil).WithLiveSessionCounts(map[string]int{}).WithSessionCounts(map[string]int{}).
		WithReserves(map[string]float64{id: 0.5}).WithLiveDebits(map[string]int{ScoreKey(account.ProviderClaude, id): 50}).WithScore(peer)
	got := s.score(account.ProviderClaude, id)
	if got.LiveSessions != 3 || got.Reserve != 0 || got.WeeklyHeadroom != peer.WeeklyHeadroom {
		t.Errorf("a peer's score was decorated: %d live, reserve %v, week %v", got.LiveSessions, got.Reserve, got.WeeklyHeadroom)
	}
	if v := s.NewSessionVerdict(account.ProviderClaude, id, time.Now()); v != *peer.PeerVerdict {
		t.Errorf("the verdict on a peer's account is %+v, want its owner's", v)
	}
}

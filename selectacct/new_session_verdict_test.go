package selectacct

import (
	"math/rand"
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/budget"
)

// PATCHES §117: a decider that has placed n sessions on a peer's account
// since its body reads the owner's verdict as the owner would judge it with n
// more live: Placed(n) on the verdict at L live is the verdict at L+n live.
func TestAPlacedVerdictIsTheOwnersVerdictOnTheHigherCount(t *testing.T) {
	rng := rand.New(rand.NewSource(117))
	now := time.Now()
	key := ScoreKey(account.ProviderClaude, "a")
	capped := 0
	for range 5000 {
		left := float64(rng.Intn(21)) / 20
		score := Score{
			AccountID:              "a",
			Provider:               account.ProviderClaude,
			Headroom:               left,
			ShortHeadroom:          float64(rng.Intn(21)) / 20,
			ShortWindowSeconds:     int64(rng.Intn(2)) * 18000,
			ShortResetAfterSeconds: int64(rng.Intn(18001)),
			WeeklyHeadroom:         left,
			WeeklyRemaining:        left,
			WeeklyResetAt:          now.Add(time.Duration(1+rng.Intn(3*86400)) * time.Second),
			Fresh:                  true,
		}
		reserves := map[string]float64{}
		if rng.Intn(3) == 0 {
			reserves["a"] = float64(rng.Intn(5)) / 10
		}
		closed := map[string]bool{key: rng.Intn(6) == 0}
		holds := &budget.Account{Cap: rng.Intn(8), Meters: []budget.Meter{{Size: 0.25, Left: 0.25 * left, Window: budgetWeek, Refills: score.WeeklyResetAt}}}
		verdictAt := func(live int) NewSessionVerdict {
			return NewScheduler([]Score{score}).WithBudgets(map[string]*budget.Account{key: holds}).WithReserves(reserves).
				WithLiveSessionCounts(map[string]int{key: live}).WithClosedAccounts(closed).
				NewSessionVerdict(account.ProviderClaude, "a", now)
		}
		live, placed := rng.Intn(5), rng.Intn(6)
		got, want := verdictAt(live).Placed(placed), verdictAt(live+placed)
		if got != want {
			t.Fatalf("Placed(%d) at %d live: %+v; the owner at %d live says %+v for %+v", placed, live, got, live+placed, want, score)
		}
		if !verdictAt(live).AtCap && want.AtCap {
			capped++
		}
	}
	if capped == 0 {
		t.Fatal("no placement brought an account to its number")
	}
}

package poolsim_test

import (
	"fmt"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/poolsim"
)

// soonest spends whatever rolls first, and claims a reset at a limit or in its
// last minutes.
type soonest struct{}

func (soonest) Place(p *poolsim.Pool, model string) string {
	var best *poolsim.Reading
	for _, a := range p.Accounts {
		if a.Provider != poolsim.ProviderOf(model) || a.Down || a.Room(model, p.Now) == 0 {
			continue
		}
		if best == nil || a.Week().Rolls.Before(best.Week().Rolls) {
			best = a
		}
	}
	if best == nil {
		return ""
	}
	return best.ID
}

func (soonest) Claim(p *poolsim.Pool, a *poolsim.Reading) bool {
	return a.Week().Left() == 0 || a.Resets[0].Expires.Sub(p.Now) <= 10*time.Minute
}

func Example() {
	sc := scenario("live 3x")
	tallies, err := poolsim.Play(sc, soonest{})
	if err != nil {
		fmt.Println(err)
		return
	}
	claude, best := tallies[accounts.ProviderClaude], poolsim.Best(sc)[accounts.ProviderClaude]
	fmt.Printf("claimed %d, expired %d, served %.0f%% of the best possible\n", claude.Claims, claude.Expired, 100*claude.Served/best.Served)
	// Output: claimed 22, expired 0, served 92% of the best possible
}

func scenario(name string) poolsim.Scenario {
	for _, sc := range poolsim.Scenarios() {
		if sc.Name == name {
			return sc
		}
	}
	panic("no scenario named " + name)
}

package main

import (
	"testing"

	"github.com/discordwell/subrouter/internal/poolsim"
)

func draw(t *testing.T, name string) poolsim.Scenario {
	t.Helper()
	for _, o := range poolsim.OrdinaryPools {
		if o.Name == name {
			return o.Draw(poolsim.Uses["heavy"], true, "", 1, 0)
		}
	}
	t.Fatalf("no ordinary pool named %q", name)
	return poolsim.Scenario{}
}

func claims(t *testing.T, sc poolsim.Scenario, spends bool) int {
	t.Helper()
	policy := NewUpstream()
	policy.Spends = spends
	tallies, err := poolsim.Play(sc, policy)
	if err != nil {
		t.Fatal(err)
	}
	return tallies[sc.Accounts[0].Provider].Claims
}

// Upstream claims a Codex credit only when told to, and a Claude reset never.
func TestUpstreamClaimsOnlyCodexCreditsAndOnlyWhenTold(t *testing.T) {
	for _, c := range []struct {
		pool   string
		spends bool
		want   bool
	}{{"3 Plus", false, false}, {"3 Plus", true, true}, {"3 Max 5x", true, false}} {
		if n := claims(t, draw(t, c.pool), c.spends); n > 0 != c.want {
			t.Errorf("%s, spends %v: %d claims", c.pool, c.spends, n)
		}
	}
}

// A session counts on its account for half an hour after it ends, and one that
// left a spent account counts there no more.
func TestEndedSessionsCountForHalfAnHour(t *testing.T) {
	sc := draw(t, "2 Plus")
	p := &poolsim.Pool{Now: sc.Start}
	for _, a := range sc.Accounts {
		p.Accounts = append(p.Accounts, &poolsim.Reading{Account: a, At: sc.Start})
	}
	u := NewUpstream()
	first, second := p.Accounts[0], p.Accounts[1]
	first.Live, second.Live = 2, 1
	u.count(p)
	first.Live, second.Live = 1, 0
	second.Meters[0].Used = second.Meters[0].Size
	u.count(p)
	if len(u.ended[first.ID]) != 1 || len(u.ended[second.ID]) != 0 {
		t.Errorf("ended sessions counted: %d on an account with room, %d on a spent one", len(u.ended[first.ID]), len(u.ended[second.ID]))
	}
	p.Now = p.Now.Add(activeFor + 1)
	u.count(p)
	if len(u.ended[first.ID]) != 0 {
		t.Error("a session still counts after half an hour")
	}
}

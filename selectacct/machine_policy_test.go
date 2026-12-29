package selectacct

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
)

// fakeMachines is a record of machines: who has a place on an account, and who uses it now.
type fakeMachines struct {
	bindings map[string][]string
	holders  map[string]string
}

func (f fakeMachines) Bindings(_ account.Provider, accountID string) []string {
	return f.bindings[accountID]
}

func (f fakeMachines) LeaseHolder(_ account.Provider, accountID string) (string, bool) {
	holder, ok := f.holders[accountID]
	return holder, ok
}

func accts(ids ...string) []account.Account {
	out := make([]account.Account, 0, len(ids))
	for _, id := range ids {
		out = append(out, account.Account{ID: id, AuthMode: account.AuthModeOAuth})
	}
	return out
}

// Where a server lends logins, the rule on sharing stands before all that the budget says: a machine takes a place on an account
// for a month, and a week's quota comes back each week. Whoever changes the order of the choice does not see that server.
func TestTheRuleOnSharingComesBeforeTheBudget(t *testing.T) {
	full := []string{"1", "2", "3", "4", "5", "6"}
	for _, tc := range []struct {
		name    string
		machine string
		view    fakeMachines
		want    string
		refused bool // whether "soon" is refused to the machine
	}{
		{"nobody has a place", "me", fakeMachines{}, "soon", false},
		{"it has a place on the other", "me", fakeMachines{bindings: map[string][]string{"later": {"me"}}}, "later", false},
		{"the other is shared already", "me", fakeMachines{bindings: map[string][]string{"later": {"1"}}}, "later", false},
		{"no place is left", "me", fakeMachines{bindings: map[string][]string{"soon": full, "later": {}}}, "later", true},
		{"no place is left, and it has one", "6", fakeMachines{bindings: map[string][]string{"soon": full}}, "soon", false},
		{"another machine uses it", "me", fakeMachines{bindings: map[string][]string{"soon": {"me"}}, holders: map[string]string{"soon": "1"}}, "later", true},
		{"it uses it itself", "me", fakeMachines{holders: map[string]string{"soon": "me"}}, "soon", false},
		{"nobody says which machine asks", "", fakeMachines{bindings: map[string][]string{"soon": full}, holders: map[string]string{"soon": "1"}}, "soon", false},
	} {
		scheduler := onBudget(
			Score{AccountID: "soon", Headroom: 0.5, ShortHeadroom: 1, WeeklyHeadroom: 0.5, WeeklyResetAt: time.Now().Add(2 * time.Hour), Fresh: true},
			Score{AccountID: "later", Headroom: 0.5, ShortHeadroom: 1, WeeklyHeadroom: 0.5, WeeklyResetAt: time.Now().Add(5 * 24 * time.Hour), Fresh: true},
		).WithMachine(tc.machine, tc.view)
		got, err := scheduler.Pick(accts("later", "soon"))
		if err != nil || got.ID != tc.want {
			t.Errorf("%s: %q (%v), want %q", tc.name, got.ID, err, tc.want)
		}
		if reason, refused := scheduler.MachineRefusal(account.Account{ID: "soon"}); refused != tc.refused || refused != (reason != "") {
			t.Errorf("%s: refused %v, since %q", tc.name, refused, reason)
		}
	}
}

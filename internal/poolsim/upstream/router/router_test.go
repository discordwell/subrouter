package router

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"path/filepath"
	"testing"
	"time"
	_ "unsafe" // for go:linkname

	"github.com/manaflow-ai/subrouter/account"
	"github.com/manaflow-ai/subrouter/internal/accounts"
	"github.com/manaflow-ai/subrouter/internal/proxy"
	"github.com/manaflow-ai/subrouter/selectacct"
	"github.com/manaflow-ai/subrouter/session"
)

// accountSelectionOptions has the fields of upstream's type of that name.
type accountSelectionOptions struct {
	allowFableAPIKeyPool     bool
	ignoreForcedAccount      bool
	oauthOnly                bool
	preferredAccountID       string
	pendingSessionCommit     *bool
	pendingSessionMoveReason *string
	placementReservation     **selectacct.PlacementReservation
}

//go:linkname accountForSession github.com/manaflow-ai/subrouter/internal/proxy.Server.accountForSessionProviderWithOptions
func accountForSession(s proxy.Server, provider accounts.Provider, agentType, sessionID string, r *http.Request, options accountSelectionOptions) (accounts.Account, string, string, error)

func pools(n int, draw *rand.Rand) []Account {
	var out []Account
	for i := range n {
		spent := func() float64 {
			return []float64{0, 100, float64(draw.IntN(101)), float64(draw.IntN(101))}[draw.IntN(4)]
		}
		a := Account{ID: fmt.Sprintf("account-%d", i), Fresh: draw.IntN(5) > 0, Sessions: draw.IntN(4)}
		a.Open = min(a.Sessions, draw.IntN(3))
		a.Windows = []Window{
			{Name: "7d", UsedPercent: spent(), Length: 168 * time.Hour, Left: time.Duration(1+draw.IntN(167)) * time.Hour},
			{Name: "5h", UsedPercent: spent(), Length: 5 * time.Hour, Left: time.Duration(1+draw.IntN(299)) * time.Minute},
		}
		if draw.IntN(4) > 0 {
			a.Windows = append(a.Windows, Window{Name: "7d_oi", Feature: "claude-fable", UsedPercent: spent(), Length: 168 * time.Hour, Left: a.Windows[0].Left})
		}
		out = append(out, a)
	}
	return out
}

// serverChoice asks upstream's server itself, with its own session file, scheduler and
// request counters.
func serverChoice(t *testing.T, claude bool, model string, pool []Account, draw func() float64) string {
	t.Helper()
	provider, agent := account.ProviderCodex, "codex"
	if claude {
		provider, agent = account.ProviderClaude, "claude"
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	server := proxy.Server{Sessions: store, ActiveSessions: proxy.NewActiveSessions(), MaxBodyBytes: 1 << 20}
	var scores []selectacct.Score
	for _, a := range pool {
		scores = append(scores, score(provider, a))
		server.Accounts = append(server.Accounts, accounts.Account{ID: a.ID, Provider: provider, AuthMode: account.AuthModeOAuth, Token: "none"})
	}
	server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(scores))
	for _, a := range pool {
		for k := range a.Sessions {
			if _, err := store.Put(agent, fmt.Sprintf("%s-%d", a.ID, k), a.ID, ""); err != nil {
				t.Fatal(err)
			}
		}
		for range a.Open {
			server.SchedulerRef.BeginInflight(provider, a.ID)
		}
	}
	r, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://127.0.0.1/v1/messages?model="+model, nil)
	if err != nil {
		t.Fatal(err)
	}
	was := spreadRandFloat
	defer func() { spreadRandFloat = was }()
	spreadRandFloat = draw
	picked, _, _, err := accountForSession(server, provider, agent, "new", r, accountSelectionOptions{})
	if err != nil {
		return ""
	}
	return picked.ID
}

func TestPlaceIsTheRealServersChoice(t *testing.T) {
	draw := rand.New(rand.NewPCG(1, 2))
	refused, placed := 0, map[string]int{}
	for i := range 80 {
		pool := pools(1+draw.IntN(5), draw)
		at := draw.Float64()
		once := func() float64 { return at }
		for _, c := range []struct {
			claude bool
			model  string
		}{{true, "claude-opus-5-6"}, {true, "claude-fable-5"}, {false, "gpt-6.2-sol"}} {
			got, want := Place(c.claude, c.model, pool, once), serverChoice(t, c.claude, c.model, pool, once)
			if got != want {
				t.Fatalf("pool %d, %s: placed on %q, upstream's server on %q\n%+v", i, c.model, got, want, pool)
			}
			if want == "" {
				refused++
			}
			placed[want]++
		}
	}
	if refused == 0 || len(placed) < 6 {
		t.Errorf("the pools were too easy to tell anything: %d refusals, places %v", refused, placed)
	}
}

func TestSpendFollowsUpstreamsRule(t *testing.T) {
	const hour = time.Hour
	for _, c := range []struct {
		name           string
		credit         Credit
		total, serving int
		want           bool
	}{
		{"spent early in the week", Credit{"a", 120 * hour, 500 * hour}, 5, 4, true},
		{"the reset lapses within the week", Credit{"a", 20 * hour, 100 * hour}, 5, 4, true},
		{"neither", Credit{"a", 20 * hour, 500 * hour}, 5, 4, false},
		{"neither, but nobody else can serve", Credit{"a", 20 * hour, 500 * hour}, 5, 1, true},
		{"the week refills within two hours", Credit{"a", hour, 100 * hour}, 5, 0, false},
	} {
		if got := len(Spend([]Credit{c.credit}, c.total, c.serving, true)) > 0; got != c.want {
			t.Errorf("%s: spends %v, want %v", c.name, got, c.want)
		}
	}
}

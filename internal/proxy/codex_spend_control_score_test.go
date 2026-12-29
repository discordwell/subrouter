package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

type spendControlRoundTripper string

func (body spendControlRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
}

// OpenAI bills some seats by use: they have no windows, but a limit of money for the month (a real answer of theirs, less
// the names). A seat with a plan may have such a limit as well, for what comes after the plan. A new chat goes by what is
// left, and to a week that is paid for before a seat that costs money.
func TestWhereANewChatGoesWhenASeatIsBilledByUse(t *testing.T) {
	money := func(used int, ends time.Duration) string {
		return fmt.Sprintf(`"spend_control":{"reached":%v,"individual_limit":{"source":"workspace_spend_controls","limit":"25000","used":"%d","remaining":"%d","used_percent":%d,"remaining_percent":%d,"reset_after_seconds":%d}}`,
			used == 100, 250*used, 250*(100-used), used, 100-used, int(ends.Seconds()))
	}
	billed := func(used int, ends time.Duration) string {
		return `{"plan_type":"self_serve_business_usage_based","rate_limit":null,` + money(used, ends) + `}`
	}
	plan := func(used int, ends time.Duration) string {
		return fmt.Sprintf(`"plan_type":"business","rate_limit":{"allowed":true,"primary_window":{"used_percent":%d,"limit_window_seconds":604800,"reset_after_seconds":%d}}`, used, int(ends.Seconds()))
	}
	const day = 24 * time.Hour
	for _, row := range []struct{ name, first, second string }{
		// Such a seat once read as wholly free, and got every new chat.
		{"a week with little left, and a seat with less", "{" + plan(96, 2*day) + "}", billed(99, 25*day)},
		{"a plan whose extra money is spent, and a plan that ends later", "{" + plan(20, 2*day) + "," + money(100, 25*day) + "}", "{" + plan(70, 6*day) + "}"},
		// Its month's end is no week that is lost: money was spent while weeks that had been paid for ran out.
		{"a week with days to go, and a seat whose month ends today", "{" + plan(40, 5*day) + "}", billed(50, day/2)},
	} {
		t.Run(row.name, func(t *testing.T) {
			pages := map[string]string{"Bearer first": row.first, "Bearer second": row.second}
			client := &http.Client{Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				return spendControlRoundTripper(pages[r.Header.Get("Authorization")]).RoundTrip(r)
			})}
			var pool []accounts.Account
			for _, id := range []string{"first", "second"} {
				pool = append(pool, accounts.Account{ID: id, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: id})
			}
			server := Server{
				AccountRef:       NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, pool, client),
				SchedulerRef:     selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
				Sessions:         newSessionStore(t),
				UsageScoreTTL:    time.Nanosecond,
				RefreshAccountFn: func(_ context.Context, account accounts.Account) (accounts.Account, error) { return account, nil },
			}
			var sweeps sync.WaitGroup // they write into its folder
			t.Cleanup(sweeps.Wait)
			server.startBackgroundScoreRefresh = func(run func()) { sweeps.Go(run) }
			server.SchedulerRef.SetUpdatedAt(time.Time{})
			server.refreshUsageScoresIfStale(t.Context())
			for n := range 5 {
				account, _, _, err := server.accountForSessionProvider(accounts.ProviderCodex, "codex", fmt.Sprint(n), codexResponsesRequest())
				if err != nil || account.ID != "first" {
					t.Fatalf("a new chat goes to the %s (%v)", account.ID, err)
				}
			}
		})
	}
}

package proxy

import (
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// Somebody signs in anew to an account whose old login still has a question open at the usage page. Whatever that brings, a reading or
// a refusal, and however late, it is of the old login: the new one's reading stands, and it may ask again when that is old.
// Nor does the new login take over what was read for the old one when its own question is refused.
func TestWhatAnOldLoginReadsIsNotTheNewOnes(t *testing.T) {
	login := func(token, version string) accounts.Account {
		return accounts.Account{ID: "one", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: token, CredentialVersion: version}
	}
	old := login("access", "old")
	for name, c := range map[string]struct {
		late  *http.Response // to the old one, after the new one has its answer
		newer accounts.Account
	}{
		"a reading comes late":                  {codexUsageResponseForTest(10), login("another", "new")},
		"a refusal comes late":                  {claudeUsage429(), login("another", "new")},
		"a refusal of the token that both have": {claudeUsage429(), login("access", "new")},
	} {
		synctest.Test(t, func(t *testing.T) {
			asked, answers := 0, []*http.Response{c.late, codexUsageResponseForTest(20), codexUsageResponseForTest(30)}
			first := make(chan struct{})
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				n := asked
				if asked++; n == 0 {
					<-first
				}
				return answers[n], nil
			})}
			ref := &AccountRef{}
			reads := func(when string, want float64, questions int) {
				t.Helper()
				got, _, err := ref.FetchUsageWindowsCached(t.Context(), client, c.newer)
				if err != nil || len(got) != 1 || got[0].UsedPercent != want || asked != questions {
					t.Errorf("%s: %s it reads %+v, %v after %d questions, want %v after %d", name, when, got, err, asked, want, questions)
				}
			}
			go func() { _, _, _ = ref.FetchUsageWindowsCached(t.Context(), client, old) }()
			synctest.Wait()
			ref.invalidateReplacedAccountUsage([]accounts.Account{old}, []accounts.Account{c.newer})
			reads("at first", 20, 2)
			time.Sleep(accounts.UsagePageTimeout - time.Second) // later than that it is no answer any more
			close(first)
			synctest.Wait()
			reads("after that", 20, 2)
			time.Sleep(usageWindowsTTL)
			reads("when its reading is old", 30, 3)
		})
	}

	answers := []*http.Response{codexUsageResponseForTest(10), claudeUsage429()}
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		answer := answers[0]
		answers = answers[1:]
		return answer, nil
	})}
	ref := &AccountRef{}
	if _, _, err := ref.FetchUsageWindowsCached(t.Context(), client, old); err != nil {
		t.Fatal(err)
	}
	if got, fresh, err := ref.FetchUsageWindowsCached(t.Context(), client, login("another", "new")); err == nil || fresh || len(got) > 0 {
		t.Errorf("a new login whose own question is refused reads %+v, fresh %v, %v", got, fresh, err)
	}
}

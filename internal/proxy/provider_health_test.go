package proxy

import (
	"net/http"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
)

// The page of accounts asks a provider whether a key is good. The key goes to that provider and nowhere that it is sent on to.
// OpenRouter says with it what a key has left, if it has a limit of its own, and what it leaves out is not made up.
func TestWhatAProviderSaysOfAKey(t *testing.T) {
	for _, row := range []struct {
		of                 accounts.Provider
		status             int
		body               string
		state, quota, left string
		used               float64
	}{
		{accounts.ProviderKimi, 302, "", "http 302", "", "", 0},
		{accounts.ProviderOpenRouter, 200, `{"data":{"limit":100,"limit_remaining":74.5,"limit_reset":"monthly"}}`, "auth ok", "live", "74.5", 25.5},
		{accounts.ProviderOpenRouter, 200, `{"data":{"limit":10,"limit_remaining":0,"limit_reset":"weekly"}}`, "auth ok", "exhausted", "0", 100},
		{accounts.ProviderOpenRouter, 200, `{"data":{"limit":0,"limit_remaining":0,"limit_reset":"daily"}}`, "auth ok", "exhausted", "0", 100},
		{accounts.ProviderOpenRouter, 200, `{"data":{"limit":null,"limit_remaining":null,"limit_reset":null}}`, "auth ok", "", "", 0},
		{accounts.ProviderOpenRouter, 200, `{"data":{}}`, "auth ok", "", "", 0},
		{accounts.ProviderOpenRouter, 401, `{}`, "bad key", "", "", 0},
		{accounts.ProviderOpenRouter, 500, `{}`, "http 500", "", "", 0},
	} {
		asked := ""
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			asked += r.URL.String() + " " + strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			answer := paidAnswer(row.status, "application/json", []byte(row.body))
			answer.Header.Set("Location", "https://elsewhere.example.com/")
			return answer, nil
		})}
		got := ProbeProviderKeyStatus(t.Context(), client, row.of, "https://provider.example.com/v1", "key")
		used, left := 0.0, ""
		if len(got.Windows) == 1 {
			used = got.Windows[0].UsedPercent
		}
		if got.Credits != nil {
			left = got.Credits.Balance
		}
		page := map[accounts.Provider]string{accounts.ProviderKimi: "models", accounts.ProviderOpenRouter: "key"}[row.of]
		if asked != "https://provider.example.com/v1/"+page+" key" || got.State != row.state || got.QuotaStatus != row.quota || got.QuotaUsageKnown != (row.quota != "") || used != row.used || left != row.left {
			t.Errorf("%s %d %s: it was asked %s, and the page has %+v", row.of, row.status, row.body, asked, got)
		}
	}
}

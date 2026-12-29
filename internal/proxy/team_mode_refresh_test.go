package proxy

import (
	"context"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// A team's vault owns the logins and renews them. A login's token for that works once, so a daemon that renewed one too ended the
// vault's login and the vault this machine's: 11 of 12 accounts were dead that way, on a laptop and a Mac mini with one store. So a
// daemon with a vault renews none of its own store, on any path, and one without a vault is the only one who can.
func TestTeamModeNeverRefreshesLocalAccounts(t *testing.T) {
	for _, vault := range []CredentialBroker{&fakeCredentialBroker{}, nil} {
		for path, runs := range map[string]func(Server){
			"the accounts are read anew": func(s Server) {
				if _, _, err := s.reloadAccounts(t.Context()); err != nil {
					t.Fatal(err)
				}
			},
			"the scores are": func(s Server) { s.refreshUsageScoresIfStale(t.Context()) },
		} {
			store := accounts.CodexStore{Dir: t.TempDir()}
			if err := store.SaveStored(accounts.StoredCodexAccount{Email: "a@example.com", Provider: accounts.ProviderCodex,
				Auth: accounts.CodexAuthFile{Tokens: &accounts.CodexTokens{AccessToken: "access", RefreshToken: "refresh", IDToken: "id"}}}); err != nil {
				t.Fatal(err)
			}
			renewed := 0
			runs(Server{
				SchedulerRef: selectacct.NewSchedulerRef(selectacct.Scheduler{}), UsageScoreTTL: time.Nanosecond, CredentialBroker: vault,
				AccountRef: NewAccountRef(store, []accounts.Account{{ID: "a@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "a"}}, nil),
				RefreshAccountFn: func(_ context.Context, a accounts.Account) (accounts.Account, error) {
					renewed++
					return a, nil
				},
			})
			if (renewed == 0) != (vault != nil) {
				t.Errorf("with a vault: %v; when %s, %d logins are renewed", vault != nil, path, renewed)
			}
		}
	}
}

package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// What keeps a login from working is said as it is. The provider refused it
// only when the provider said so, and a person is sent to sign in only when
// that helps.
func TestARefusalBlamesTheProviderOnlyForWhatItSaid(t *testing.T) {
	const claude, codex = accounts.ProviderClaude, accounts.ProviderCodex
	unavailable := func(what string) error {
		return fmt.Errorf("%w: %s", agentclaude.ErrCredentialUnavailable, what)
	}
	for name, tc := range map[string]struct {
		provider          accounts.Provider
		cause             error
		refused, signedIn bool // by the provider; whether a sign-in helps
	}{
		"a renewal refused by Claude":  {claude, errors.New(`Claude OAuth refresh failed: 400 Bad Request: {"error":"invalid_grant"}`), true, true},
		"a renewal refused by OpenAI":  {codex, &accounts.CodexAuthRefreshError{StatusCode: 401, ProviderCode: "refresh_token_reused"}, true, true},
		"a full disk":                  {claude, fmt.Errorf("%w: no space left on device", fsutil.ErrNoRoom), false, false},
		"a full disk, Codex":           {codex, fmt.Errorf("%w: no space left on device", fsutil.ErrNoRoom), false, false},
		"a list that cannot be read":   {claude, unavailable("the Claude profile list /state/claude.json cannot be read (unexpected end of JSON input)"), false, false},
		"a Keychain that is locked":    {claude, unavailable("the credential store has not answered for 15m0s (4 reads): exit status 36"), false, false},
		"a lock of another user":       {claude, unavailable("take the Claude credential lock: permission denied"), false, false},
		"a profile that is gone":       {claude, fmt.Errorf("Claude profile %q %w", "one", agentclaude.ErrNoProfile), false, false},
		"a torn Claude login":          {claude, errors.New("unreadable credential from credentials file (bytes=40): unexpected end of JSON input"), false, true},
		"a Claude login without token": {claude, errors.New(`Claude profile "one" has no access token`), false, true},
		"a torn Codex login":           {codex, &accounts.UnreadableRecordError{Path: "/state/one.json", Login: "one", Err: errors.New("unexpected end of JSON input")}, false, true},
		"a closed Codex login":         {codex, &accounts.UnreadableRecordError{Path: "/state/one.json", Login: "one", Err: syscall.EACCES}, false, false},
		"a login that Codex may use":   {codex, &accounts.CodexUnisolatedCredentialError{}, false, true},
		"a login of another host":      {codex, &accounts.CodexForeignHostClaimError{Account: "one", ClaimHost: "box", LocalHost: "laptop"}, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("SUBROUTER_STATE_DIR", t.TempDir()) // the daemon writes down what Claude refused
			store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
			if err != nil {
				t.Fatal(err)
			}
			var pool []accounts.Account
			var scores []selectacct.Score
			for _, id := range []string{"one", "two"} {
				pool = append(pool, accounts.Account{ID: id, Provider: tc.provider, AuthMode: accounts.AuthModeOAuth, Token: "tok-" + id})
				scores = append(scores, selectacct.Score{AccountID: id, Provider: tc.provider, Headroom: 1, ShortHeadroom: 1})
			}
			ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, pool, nil)
			server := Server{Sessions: store, MaxBodyBytes: 1 << 20, AccountRef: ref, SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(scores)),
				RefreshAccountFn: func(_ context.Context, account accounts.Account) (accounts.Account, error) {
					ref.noteCredResult(account, tc.cause)
					return account, tc.cause
				},
			}
			daemon := httptest.NewServer(server.Handler())
			defer daemon.Close()
			path := map[accounts.Provider]string{claude: "/v1/messages", codex: "/v1/responses"}[tc.provider]
			for range 2 { // while it is tried, and by what is on record
				request, _ := http.NewRequest(http.MethodPost, daemon.URL+path, strings.NewReader(`{"model":"m","messages":[]}`))
				request.Header = http.Header{"X-Subrouter-Agent": {string(tc.provider)}, "X-Subrouter-Session": {"chat"}}
				response, err := http.DefaultClient.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				body, _ := io.ReadAll(response.Body)
				response.Body.Close()
				told, reason := string(body), response.Header.Get(subrouterReasonHeader)
				if response.StatusCode != http.StatusServiceUnavailable || !strings.Contains(told, `"one"`) || !strings.Contains(told, `"two"`) {
					t.Errorf("a turn is answered %d %s", response.StatusCode, told)
				}
				if blamed := strings.Contains(told, " refused the login"); blamed != tc.refused || blamed == strings.Contains(told, tc.cause.Error()) {
					t.Errorf("the provider refused: %v; told %s", tc.refused, told)
				}
				if sent := strings.Contains(told, "re-a"); sent != tc.signedIn || sent == strings.Contains(told, "without a new sign-in") {
					t.Errorf("a sign-in helps: %v; told %s", tc.signedIn, told)
				}
				if want := map[bool]string{true: loginRefusedReason, false: loginUnusableReason}[tc.refused]; reason != want {
					t.Errorf("the reason is %q, want %q", reason, want)
				}
			}

			// A caller that may not know the accounts hears no more than that.
			hidden := httptest.NewRequest(http.MethodPost, "/", nil)
			hidden = hidden.WithContext(context.WithValue(hidden.Context(), requestCallerKey{}, requestCaller{role: accesstoken.RoleMembership}))
			told := refusedLoginsMessage(hidden, tc.provider, []refusedLogin{{accountID: "one", cause: tc.cause}})
			if strings.Contains(told, "refused") != tc.refused || strings.Contains(told, "one") || strings.Contains(told, "/state") {
				t.Errorf("a member is told %s", told)
			}
		})
	}
}

// The accounts whose folder can be listed are on the status pages, whatever the
// other folder looks like.
func TestAnUnlistableFolderHidesNoOtherAccounts(t *testing.T) {
	root := t.TempDir()
	claudeStore := agentclaude.Store{Dir: filepath.Join(root, "claude")}
	if err := claudeStore.ImportProfileCredential("harbor", agentclaude.CredentialInfo{AccessToken: "a", RefreshToken: "b", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(root, "accounts")
	if err := os.WriteFile(folder, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	offline := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("offline") })}
	ref := &AccountRef{store: accounts.CodexStore{Dir: folder}, claudeStore: claudeStore, client: offline}
	var pages [2][]AccountStatus
	pages[0] = ref.Statuses(context.Background(), false)
	for _, status := range ref.usageStatusesLive(context.Background()) {
		pages[1] = append(pages[1], status.AccountStatus)
	}
	for _, page := range pages {
		if len(page) != 2 || page[0].ID != "harbor" || page[1].Provider != accounts.ProviderCodex || !strings.Contains(page[1].Error, folder) {
			t.Errorf("the page has %+v, want the Claude account and what is wrong with the folder", page)
		}
	}
}

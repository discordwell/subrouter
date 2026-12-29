package proxy

import (
	"cmp"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// A login that ends in some days, or that Anthropic has ended, is told to whoever sits at the daemon's machine, with the
// command that helps, until somebody has signed in. Over a box's socket nobody is told, since that command helps nobody
// there. Anthropic is not asked again about a login that it has ended. A daemon that has just begun has the rows of the
// one before it, which do not say why a login fails: it says that it does not know, and so nobody takes a need for done.
func TestWhoIsToldOfALoginThatEnds(t *testing.T) {
	asked := map[string]int{}
	anthropic := proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		login := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if r.Method == http.MethodPost && login == "" {
			return paidAnswer(400, "application/json", []byte(`{"error":"invalid_grant","error_description":"Refresh token not found or invalid"}`)), nil
		}
		if asked[login]++; login == "ended" {
			return paidAnswer(401, "application/json", []byte(`{"type":"error","error":{"type":"authentication_error","message":"OAuth access token has been revoked."}}`)), nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})
	ref := &AccountRef{store: accounts.CodexStore{Dir: t.TempDir()}, claudeStore: agentclaude.Store{Dir: t.TempDir()}, client: &http.Client{Transport: anthropic}}
	signsIn := func(name, token string, until time.Duration) {
		expires := time.Now().Add(map[bool]time.Duration{true: -time.Hour, false: time.Hour}[token == "to be renewed"])
		if err := ref.claudeStore.ImportProfileCredential(name, agentclaude.CredentialInfo{AccessToken: token, RefreshToken: token + "-r",
			ExpiresAt: expires.UnixMilli(), RefreshTokenExpiresAt: time.Now().Add(until).UnixMilli()}); err != nil {
			t.Fatal(err)
		}
	}
	const day = 24 * time.Hour
	told := func(from string) string {
		r, page := httptest.NewRequest(http.MethodGet, PeersUsageStatusPath, nil), httptest.NewRecorder()
		r.RemoteAddr = from
		Server{AccountRef: ref}.handlePeersUsageStatus(page, r)
		return page.Body.String()
	}
	signsIn("a", "ended", 24*day)
	ref.usageStatusCache = []AccountUsageStatus{{AccountStatus: AccountStatus{ID: "a", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, AuthChecked: true}}}
	if page := told("127.0.0.1:5"); strings.Contains(page, "needs") {
		t.Errorf("before it has read its accounts it says %s", page)
	}
	ref.usageStatusCache[0].AuthMode = accounts.AuthModeAPIKey // one that is not taken reads the same, and that lasts
	if page := told("127.0.0.1:5"); !strings.Contains(page, "needs") {
		t.Errorf("with a key that does not work it says %s", page)
	}
	for _, login := range []struct {
		token string
		until time.Duration
		told  bool
	}{{"ended", 24 * day, true}, {"new", 24 * day, false}, {"to be renewed", 24 * day, true}, {"newer", 24 * day, false}, {"soon", 4 * day, true}, {"later", 24 * day, false}} {
		signsIn("a", login.token, login.until)
		first := 0
		for range 3 {
			ref.UsageStatusesFresh(t.Context())
			first = cmp.Or(first, asked[login.token])
		}
		here, box := told("127.0.0.1:5"), told("@")
		if strings.Contains(here, "sr claude addr a") != login.told || !strings.Contains(here, "needs") || strings.Contains(box, "sr claude") {
			t.Errorf("%s: it says %s here, and on a box %s", login.token, here, box)
		}
		if first == 0 && login.token != "to be renewed" || login.token == "ended" && asked["ended"] != first {
			t.Errorf("%s: Anthropic was asked %d times, and then %d", login.token, first, asked[login.token])
		}
	}
}

// An account may go by any name. The list has the address of its login all the same, which Claude Code writes beside it.
func TestTheListHasTheAddressOfALogin(t *testing.T) {
	store := agentclaude.Store{Dir: t.TempDir()}
	for _, name := range []string{"work", "nofile", "direct@example.com"} {
		if err := store.ImportProfileCredential(name, agentclaude.CredentialInfo{AccessToken: "token", RefreshToken: "refresh", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(store.PreferredInstancePath(store.InstancePath("work")), ".claude.json"), []byte(`{"oauthAccount":{"emailAddress":" Owner@Example.com "}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ref := &AccountRef{store: accounts.CodexStore{Dir: t.TempDir()}, claudeStore: store, client: &http.Client{Transport: proxyRoundTripFunc(func(*http.Request) (*http.Response, error) { return claudeUsageOK(), nil })}}
	got := map[string]string{}
	for _, row := range ref.UsageStatuses(t.Context()) {
		got[row.ID] = row.Email
	}
	if want := map[string]string{"work": "owner@example.com", "nofile": "", "direct@example.com": "direct@example.com"}; !maps.Equal(got, want) {
		t.Errorf("the list has %v, want %v", got, want)
	}
}

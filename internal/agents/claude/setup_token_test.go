package claude

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

const testSetupToken = "sk-ant-oat01-TESTTOKENTESTTOKENTESTTOKENTESTTOKENTESTTOKENTESTTOKENTESTTOKENTESTTOKENTESTTOKENTESTTOK-FAKEFAKEAA"

func TestValidateSetupTokenShape(t *testing.T) {
	cases := []struct {
		name  string
		token string
		want  string
	}{
		{"valid", testSetupToken, ""},
		{"empty", "", "empty"},
		{"api key", "sk-ant-api03-" + strings.Repeat("x", 60), "API key"},
		{"wrong prefix", "ghp_" + strings.Repeat("x", 60), "must start with"},
		{"short", "sk-ant-oat01-abc", "unexpected length"},
		{"whitespace", "sk-ant-oat01-" + strings.Repeat("x", 30) + " " + strings.Repeat("x", 30), "whitespace"},
	}
	for _, tc := range cases {
		err := ValidateSetupToken(tc.token)
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: unexpected error %v", tc.name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want containing %q", tc.name, err, tc.want)
		}
	}
}

func TestImportProfileCredentialAcceptsSetupTokenAndPreservesScopes(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	credential := SetupTokenCredential(testSetupToken, time.Now())
	if err := store.ImportProfileCredential("work", credential); err != nil {
		t.Fatalf("import setup token: %v", err)
	}
	profile, ok := store.FindProfile("work")
	if !ok {
		t.Fatal("profile was not registered")
	}
	body, err := os.ReadFile(filepath.Join(store.InstancePath(profile.Name), ".credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"accessToken"`, `"scopes"`, `"user:inference"`, `"expiresAt"`} {
		if !strings.Contains(string(body), want) {
			t.Errorf("credential file missing %s", want)
		}
	}
	if strings.Contains(string(body), "refreshToken") {
		t.Error("credential file must not carry an empty refreshToken")
	}
	stored, err := store.ReadCredential(context.Background(), store.ClaudeConfigDir(profile.Name))
	if err != nil {
		t.Fatal(err)
	}
	if !stored.Equal(credential) {
		t.Fatalf("stored credential = %+v, want %+v", *stored, credential)
	}

	expired := SetupTokenCredential(testSetupToken, time.Now().Add(-SetupTokenLifetime-time.Hour))
	if err := store.ImportProfileCredential("stale", expired); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired setup token import error = %v, want expired", err)
	}
	if err := store.ImportProfileCredential("bare", CredentialInfo{AccessToken: "access"}); err == nil {
		t.Fatal("refresh-less credential without expiry must be rejected")
	}
}

// A setup token is never renewed, by a forced refresh neither, which once took
// the account out of the pool as dead. After its year it ends with the words
// that the proxy knows a dead login by.
func TestRefreshPathsKeepSetupTokenUsableUntilExpiry(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("a setup token must never trigger an OAuth refresh request")
		return nil, nil
	})}
	for _, live := range []bool{true, false} {
		swapKeychain(t, newFakeKeychain())
		store := Store{Dir: t.TempDir()}
		if err := store.ImportProfileCredential("work", SetupTokenCredential(testSetupToken, time.Now())); err != nil {
			t.Fatal(err)
		}
		if !live {
			ended := SetupTokenCredential(testSetupToken, time.Now().AddDate(-1, 0, -2))
			if err := store.WriteCredential(context.Background(), store.ClaudeConfigDir("work"), ended); err != nil {
				t.Fatal(err)
			}
		}
		profile, _ := store.FindProfile("work")
		for name, refresh := range map[string]func(context.Context, *http.Client, Profile) (accounts.Account, bool, error){
			"RefreshCredentialIfExpired": store.RefreshCredentialIfExpired, "ForceRefreshCredential": store.ForceRefreshCredential,
		} {
			account, refreshed, err := refresh(context.Background(), client, profile)
			if live && (err != nil || refreshed || account.Token != testSetupToken) {
				t.Errorf("%s = (%q, %v, %v)", name, account.Token, refreshed, err)
			}
			if !live && (err == nil || !strings.Contains(err.Error(), "no usable credential") || !strings.Contains(err.Error(), "sr claude add work")) {
				t.Errorf("%s after its year: %v", name, err)
			}
		}
	}
}

func TestVerifyAccessTokenClassifiesAnthropicAnswer(t *testing.T) {
	var status int
	var sawAuth, sawBeta string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		sawBeta = r.Header.Get("anthropic-beta")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"invalid token"}}`))
	}))
	defer server.Close()
	previous := messagesURL
	messagesURL = server.URL
	defer func() { messagesURL = previous }()

	for _, tc := range []struct {
		status   int
		rejected bool
		fails    bool
	}{
		{http.StatusOK, false, false},
		{http.StatusTooManyRequests, false, false},
		{http.StatusBadRequest, false, false},
		{http.StatusUnauthorized, true, true},
		{http.StatusForbidden, true, true},
		{http.StatusBadGateway, false, true},
	} {
		status = tc.status
		err := VerifyAccessToken(context.Background(), server.Client(), testSetupToken)
		if (err != nil) != tc.fails {
			t.Errorf("status %d: err = %v, want failure=%v", tc.status, err, tc.fails)
		}
		if errors.Is(err, ErrSetupTokenRejected) != tc.rejected {
			t.Errorf("status %d: rejected = %v, want %v (err %v)", tc.status, errors.Is(err, ErrSetupTokenRejected), tc.rejected, err)
		}
	}
	if sawAuth != "Bearer "+testSetupToken {
		t.Errorf("Authorization = %q", sawAuth)
	}
	if !strings.Contains(sawBeta, oauthBetaHeader) || !strings.Contains(sawBeta, "claude-code-20250219") {
		t.Errorf("anthropic-beta = %q, want Claude Code probe shape", sawBeta)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Anthropic refuses a setup token its usage for want of a scope. Any other 403
// may pass, and must keep being retried.
func TestFetchUsageReportsScopeDenialDistinctly(t *testing.T) {
	for body, denied := range map[string]bool{
		`{"type":"error","error":{"type":"permission_error","message":"OAuth token does not meet scope requirement user:profile","details":{"error_code":"oauth_scope_insufficient"}}}`: true,
		`{"type":"error","error":{"type":"permission_error","message":"account disabled"}}`:                                                                                             false,
	} {
		_, err := FetchUsage(context.Background(), answering(http.StatusForbidden, body), testSetupToken)
		var scope *UsageScopeError
		if err == nil || errors.As(err, &scope) != denied {
			t.Errorf("%s: %v, want a scope error: %v", body, err, denied)
		}
	}
}

func TestLacksUsageScopeOnlyForRecordedScopesWithoutProfile(t *testing.T) {
	setup := SetupTokenCredential(testSetupToken, time.Now())
	if !setup.LacksUsageScope() {
		t.Fatal("a setup token carries only user:inference and cannot read usage")
	}
	login := CredentialInfo{AccessToken: "a", RefreshToken: "r", Scopes: []string{"user:inference", "user:profile"}}
	if login.LacksUsageScope() {
		t.Fatal("a login credential with user:profile can read usage")
	}
	unknown := CredentialInfo{AccessToken: "a", RefreshToken: "r"}
	if unknown.LacksUsageScope() {
		t.Fatal("a credential with no recorded scopes must still be asked")
	}
}

func TestVerifyAccessTokenIdentityReadsOrganizationAndWeeklyReset(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("anthropic-organization-id", "org-a")
		w.Header().Set("anthropic-ratelimit-unified-7d-reset", "1792076400")
		// A weekly-exhausted account still identifies itself.
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	previous := messagesURL
	messagesURL = server.URL
	defer func() { messagesURL = previous }()

	identity, err := VerifyAccessTokenIdentity(context.Background(), server.Client(), testSetupToken)
	if err != nil {
		t.Fatal(err)
	}
	if identity.OrganizationID != "org-a" {
		t.Fatalf("organization = %q, want org-a", identity.OrganizationID)
	}
	if want := time.Unix(1792076400, 0); !identity.WeeklyResetAt.Equal(want) {
		t.Fatalf("weekly reset = %v, want %v", identity.WeeklyResetAt, want)
	}
}

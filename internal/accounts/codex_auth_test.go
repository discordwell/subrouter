package accounts

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A dead login is asked about once: its record keeps the provider's refusal, and `sr codex trace` shows it. A 500 before that ends
// no login.
func TestADeadLoginIsAskedAboutOnce(t *testing.T) {
	store := CodexStore{Dir: t.TempDir()}
	stale := storedOAuthAccount("founders@example.com", "old", time.Now().Add(-time.Hour))
	if err := store.SaveStored(stale); err != nil {
		t.Fatal(err)
	}
	calls := 0
	client := &http.Client{Transport: codexRoundTripFunc(func(*http.Request) (*http.Response, error) {
		if calls++; calls == 1 {
			return jsonResponse(http.StatusInternalServerError, `{}`), nil
		}
		return jsonResponse(http.StatusUnauthorized, `{"error":{"message":"Your refresh token has already been used to generate a new access token.","code":"refresh_token_reused"}}`), nil
	})}
	for attempt, want := range []int{1, 2, 2} {
		if _, _, err := store.RefreshStoredIfExpired(context.Background(), client, stale); err == nil || calls != want {
			t.Fatalf("attempt %d: %v after %d calls, want an error after %d", attempt+1, err, calls, want)
		}
	}
	if stored, _, _ := store.FindStored(stale.Email); stored.Auth.RefreshFailure == nil || !strings.Contains(fmt.Sprint(stored.Breadcrumbs), "refresh_token_reused") {
		t.Errorf("the record keeps %+v and %+v", stored.Auth.RefreshFailure, stored.Breadcrumbs)
	}
}

// No log line and no record of what was done to a login shows a token.
func TestARenewalWritesNoTokenDown(t *testing.T) {
	store := CodexStore{Dir: t.TempDir()}
	stale := storedOAuthAccount("founders@example.com", "old", time.Now().Add(-time.Hour))
	if err := store.SaveStored(stale); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	defer slog.SetDefault(slog.Default())
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	client := &http.Client{Transport: codexRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return refreshResponse("new", "founders@example.com", time.Now().Add(time.Hour)), nil
	})}
	renewed, _, err := store.RefreshStoredIfExpired(context.Background(), client, stale)
	crumbs, _ := json.Marshal(renewed.Breadcrumbs)
	said := logs.String() + string(crumbs)
	if err != nil || !strings.Contains(said, "refresh_succeeded") || !strings.Contains(said, "codex oauth refresh") {
		t.Fatalf("the renewal left no trace (%v):\n%s", err, said)
	}
	for _, tokens := range []*CodexTokens{stale.Auth.Tokens, renewed.Auth.Tokens} {
		for _, secret := range []string{tokens.RefreshToken, tokens.AccessToken, tokens.IDToken} {
			if strings.Contains(said, secret) {
				t.Fatalf("%q stands in\n%s", secret, said)
			}
		}
	}
}

// `sr` renews a login only once the daemon can hear of it: or the daemon goes on with the one that it has in its memory, which
// OpenAI has spent by then.
func TestTheDaemonHearsOfARenewalFirst(t *testing.T) {
	store := CodexStore{Dir: t.TempDir()}
	account := storedOAuthAccount("founders@example.com", "old", time.Now().Add(-time.Hour))
	if err := store.SaveStored(account); err != nil {
		t.Fatal(err)
	}
	told := false
	client := &http.Client{Transport: codexRoundTripFunc(func(*http.Request) (*http.Response, error) {
		if !told {
			t.Error("OpenAI is asked before the daemon has heard of it")
		}
		return refreshResponse("new", account.Email, time.Now().Add(time.Hour)), nil
	})}
	untold := errors.New("nobody can be told")
	if _, renewed, err := store.RefreshStoredIfExpiredBeforeRefresh(context.Background(), client, account, func() error { return untold }); renewed || !errors.Is(err, untold) {
		t.Errorf("renewed %v (%v), and nobody could be told", renewed, err)
	}
	if _, renewed, err := store.RefreshStoredIfExpiredBeforeRefresh(context.Background(), client, account, func() error { told = true; return nil }); !renewed || err != nil {
		t.Errorf("renewed %v (%v)", renewed, err)
	}
}

// Codex renews its login itself. So before `sr switch` gives it another, the record takes what Codex has, and is Codex's from then
// on: the daemon does not serve it. It takes no older login, none of another workspace of the same person, and nothing before the
// daemon can hear of it.
func TestTheRecordTakesWhatCodexHasRenewed(t *testing.T) {
	const name = "founders@example.com"
	untold := errors.New("nobody can be told")
	for what, c := range map[string]struct {
		codex CodexAuthFile
		told  error
		taken bool
	}{
		"renewed by Codex":      {codex: storedOAuthAccount(name, "codex", time.Now().Add(2*time.Hour)).Auth, taken: true},
		"nobody can be told":    {codex: storedOAuthAccount(name, "codex", time.Now().Add(2*time.Hour)).Auth, told: untold},
		"older than the record": {codex: storedOAuthAccount(name, "codex", time.Now().Add(30*time.Minute)).Auth},
		"of another workspace":  {codex: ownerAuth(name, "user:"+name, "another", "codex-refresh")},
	} {
		t.Setenv("CODEX_HOME", t.TempDir())
		store, record := CodexStore{Dir: t.TempDir()}, storedOAuthAccount(name, "stored", time.Now().Add(time.Hour))
		record.OAuthCredentialOrigin = CodexOAuthOriginIsolatedServerLogin
		if err := errors.Join(store.SaveStored(record), WriteActiveCodexAuth(c.codex)); err != nil {
			t.Fatal(err)
		}
		taken, saved, err := store.SyncActiveToStoreBeforeSave(func() error { return c.told })
		stored, _, _ := store.FindStoredKey(name)
		origin, login := CodexOAuthOriginIsolatedServerLogin, "stored-refresh"
		if c.taken {
			origin, login = CodexOAuthOriginInteractiveImport, "codex-refresh"
		}
		if saved != c.taken || !errors.Is(err, c.told) || saved && taken.Email != name || stored.OAuthCredentialOrigin != origin || stored.Auth.Tokens.RefreshToken != login {
			t.Errorf("%s: taken %v (%v), and the record is of %q with %q", what, saved, err, stored.OAuthCredentialOrigin, stored.Auth.Tokens.RefreshToken)
		}
	}
}

// A switch that waited for a renewal of the same account goes by what the
// renewal left, and not by the record that it read before it waited.
func TestASwitchThatWaitedForARenewalKeepsTheRenewedLogin(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	store := CodexStore{Dir: t.TempDir()}
	const email = "founders@example.com"
	if err := store.SaveStored(storedOAuthAccount(email, "due", time.Now().Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	if err := WriteActiveCodexAuth(storedOAuthAccount(email, "own", time.Now().Add(time.Minute)).Auth); err != nil {
		t.Fatal(err)
	}
	renewal, err := store.lockStoredAccount(email)
	if err != nil {
		t.Fatal(err)
	}
	switched := make(chan error, 1)
	go func() {
		_, _, err := store.SyncActiveToStoreBeforeSave(nil)
		switched <- err
	}()
	time.Sleep(300 * time.Millisecond) // it has read the record and waits
	if err := store.saveStoredUnlocked(storedOAuthAccount(email, "renewed", time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(renewal.Close(), <-switched); err != nil {
		t.Fatal(err)
	}
	if got := storedRefreshToken(t, store, email); got != "renewed-refresh" {
		t.Fatalf("the record holds %q, want the renewed login", got)
	}
}

// A key is its vendor's alone and goes to nobody else: a turn goes by the provider that the record names, and one without a name is
// OpenAI's, whose keys alone begin with sk-. One label may stand at two vendors, and "work" is another key than "work-2" (found
// 2026-12-29).
func TestAKeyIsItsVendorsAlone(t *testing.T) {
	store := CodexStore{Dir: t.TempDir()}
	good := map[string]StoredCodexAccount{}
	for _, c := range []struct {
		provider       Provider
		label, key, id string // the id is "" where the key is refused
	}{
		{ProviderCodex, "work-2", "sk-2", "apikey:work-2"},
		{"", " work", " sk-1\n", "apikey:work"}, // as somebody pastes it
		{ProviderQwenToken, "work", "sk-sp-3", "qwen-token:work"},
		{ProviderGrok, "work", "xai-4", "grok:work"},
		{ProviderCodex, "other", "xai-5", ""},
		{ProviderCodex, "other", " ", ""},
		{ProviderGrok, "other", "", ""},
		{ProviderGrok, " ", "xai-6", ""},
	} {
		account, existed, err := store.AddProviderAPIKey(c.provider, c.label, c.key)
		if existed || (err == nil) != (c.id != "") || account.Email != c.id {
			t.Errorf("%s %q: stored as %q, was there %v (%v), want %q", c.provider, c.label, account.Email, existed, err, c.id)
		}
		if c.id != "" {
			good[c.id] = StoredCodexAccount{Provider: c.provider, Auth: CodexAuthFile{OpenAIAPIKey: strings.TrimSpace(c.key)}}
		}
	}
	for id, want := range good {
		if got, _, err := store.FindStoredKey(id); err != nil || got.Auth.OpenAIAPIKey != want.Auth.OpenAIAPIKey || got.ProviderOrDefault() != want.ProviderOrDefault() {
			t.Errorf("%s has the key %q of %s (%v)", id, got.Auth.OpenAIAPIKey, got.ProviderOrDefault(), err)
		}
	}
}

type codexRoundTripFunc func(*http.Request) (*http.Response, error)

func (f codexRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func storedOAuthAccount(email, tokenPrefix string, exp time.Time) StoredCodexAccount {
	return StoredCodexAccount{
		Email:   email,
		AddedAt: time.Now().UTC().Format(time.RFC3339),
		Auth: CodexAuthFile{AuthMode: "chatgpt", Tokens: &CodexTokens{
			AccessToken:  testCodexJWT(email, tokenPrefix+"-access", exp),
			RefreshToken: tokenPrefix + "-refresh",
			IDToken:      testCodexJWT(email, tokenPrefix+"-id", exp),
		}},
	}
}

func refreshResponse(tokenPrefix, email string, exp time.Time) *http.Response {
	body, _ := json.Marshal(map[string]string{
		"access_token":  testCodexJWT(email, tokenPrefix+"-access", exp),
		"refresh_token": tokenPrefix + "-refresh",
		"id_token":      testCodexJWT(email, tokenPrefix+"-id", exp),
	})
	return jsonResponse(http.StatusOK, string(body))
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func testCodexJWT(email, jwtID string, exp time.Time) string {
	header, _ := json.Marshal(map[string]string{"alg": "none", "typ": "JWT"})
	payload, _ := json.Marshal(map[string]any{
		"exp":                         exp.Unix(),
		"iat":                         time.Now().Add(-time.Minute).Unix(),
		"jti":                         jwtID,
		"https://api.openai.com/auth": map[string]any{"chatgpt_user_id": "user:" + email, "chatgpt_account_id": "workspace:" + email},
		"https://api.openai.com/profile": map[string]any{
			"email": email,
		},
	})
	return base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func workspaceAuth(email, workspace, generation string) CodexAuthFile {
	claims, _ := json.Marshal(map[string]any{
		"email": email, "exp": time.Now().Add(time.Hour).Unix(), "jti": generation,
		"https://api.openai.com/auth": map[string]string{"chatgpt_account_id": workspace, "chatgpt_user_id": "fixture-user"},
	})
	token := "header." + base64.RawURLEncoding.EncodeToString(claims) + ".signature"
	return CodexAuthFile{AuthMode: "chatgpt", Tokens: &CodexTokens{
		AccessToken: token, IDToken: token, RefreshToken: generation, AccountID: workspace,
	}}
}

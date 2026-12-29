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

// A dead login is asked about once: its record keeps the provider's refusal. A
// 500 before that ends no login.
func TestRefreshStoredIfExpiredCachesTerminalRefreshError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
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
		return jsonResponse(http.StatusUnauthorized, `{"error":{"message":"Your refresh token has already been used to generate a new access token. Please try signing in again.","type":"invalid_request_error","code":"refresh_token_reused"}}`), nil
	})}
	for attempt, want := range []int{1, 2, 2} {
		if _, _, err := store.RefreshStoredIfExpired(context.Background(), client, stale); err == nil || calls != want {
			t.Fatalf("attempt %d: %v after %d calls, want an error after %d", attempt+1, err, calls, want)
		}
	}
	stored, _, _ := store.FindStored("founders@example.com")
	if stored.Auth.RefreshFailure == nil || stored.Auth.RefreshFailure.ProviderCode != "refresh_token_reused" {
		t.Fatalf("the record keeps %+v", stored.Auth.RefreshFailure)
	}
	if !strings.Contains(fmt.Sprint(stored.Breadcrumbs), "refresh_token_reused") {
		t.Fatal("sr codex trace does not say why the login ended")
	}
}

func TestRefreshStoredIfExpiredSyncsActiveAuthWhenActiveAccountRefreshes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store := CodexStore{Dir: t.TempDir()}
	stale := storedOAuthAccount("founders@example.com", "old", time.Now().Add(-time.Hour))
	if err := store.SaveStored(stale); err != nil {
		t.Fatal(err)
	}
	if err := WriteActiveCodexAuth(stale.Auth); err != nil {
		t.Fatal(err)
	}

	client := &http.Client{Transport: codexRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return refreshResponse("new", "founders@example.com", time.Now().Add(time.Hour)), nil
	})}

	if _, _, err := store.RefreshStoredIfExpired(context.Background(), client, stale); err != nil {
		t.Fatal(err)
	}
	active, ok, err := ReadActiveCodexAuth()
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("missing active auth")
	}
	if active.Tokens.RefreshToken != "new-refresh" {
		t.Fatalf("active refresh token = %q, want new-refresh", active.Tokens.RefreshToken)
	}
}

func TestRefreshStoredReloadsFreshCredentialBeforeIsolationDecision(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := CodexStore{
		Dir: t.TempDir(), DisableActiveAuthSync: true, RequireIsolatedOAuth: true,
	}
	staleView := storedOAuthAccount("founders@example.com", "isolated", time.Now().Add(time.Hour))
	staleView.OAuthCredentialOrigin = CodexOAuthOriginIsolatedServerLogin
	if err := store.SaveStored(staleView); err != nil {
		t.Fatal(err)
	}
	exported := staleView
	exported.OAuthCredentialOrigin = CodexOAuthOriginInteractiveImport
	if err := store.SaveStored(exported); err != nil {
		t.Fatal(err)
	}

	_, refreshed, err := store.RefreshStoredIfExpired(context.Background(), nil, staleView)
	var unisolated *CodexUnisolatedCredentialError
	if !errors.As(err, &unisolated) {
		t.Fatalf("refresh error = %v, want CodexUnisolatedCredentialError", err)
	}
	if refreshed {
		t.Fatal("stale isolated view was accepted after stored export")
	}
}

func TestImportActiveClearsIsolatedServerLoginOrigin(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := CodexStore{Dir: t.TempDir()}
	isolated := storedOAuthAccount("founders@example.com", "isolated", time.Now().Add(time.Hour))
	isolated.OAuthCredentialOrigin = CodexOAuthOriginIsolatedServerLogin
	if err := store.SaveStored(isolated); err != nil {
		t.Fatal(err)
	}
	interactive := storedOAuthAccount("founders@example.com", "interactive", time.Now().Add(time.Hour))
	if err := WriteActiveCodexAuth(interactive.Auth); err != nil {
		t.Fatal(err)
	}

	imported, existed, err := store.ImportActive()
	if err != nil {
		t.Fatal(err)
	}
	if !existed {
		t.Fatal("existing account was not replaced")
	}
	if imported.OAuthCredentialOrigin != CodexOAuthOriginInteractiveImport {
		t.Fatalf("OAuth origin = %q, want interactive import", imported.OAuthCredentialOrigin)
	}
}

// No log line and no record of what was done to a login shows a token.
func TestARenewalWritesNoTokenDown(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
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

func TestSyncActiveToStoreDoesNotOverwriteNewerStoredToken(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := CodexStore{Dir: t.TempDir()}
	stale := storedOAuthAccount("founders@example.com", "old", time.Now().Add(-time.Hour))
	fresh := storedOAuthAccount("founders@example.com", "new", time.Now().Add(time.Hour))
	if err := store.SaveStored(fresh); err != nil {
		t.Fatal(err)
	}
	if err := WriteActiveCodexAuth(stale.Auth); err != nil {
		t.Fatal(err)
	}

	if err := store.SyncActiveToStore(); err != nil {
		t.Fatal(err)
	}
	got, found, err := store.FindStored("founders@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("missing stored account")
	}
	if got.Auth.Tokens.RefreshToken != "new-refresh" {
		t.Fatalf("stored refresh token = %q, want new-refresh", got.Auth.Tokens.RefreshToken)
	}
}

// A switch that waited for a renewal of the same account goes by what the
// renewal left, and not by the record that it read before it waited.
func TestASwitchThatWaitedForARenewalKeepsTheRenewedLogin(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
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
	go func() { switched <- store.SyncActiveToStore() }()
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

// The sync reports the record it re-stamped with ~/.codex's credential, and
// nothing when it kept a newer stored credential (PATCHES §136).
func TestSyncActiveToStoreBeforeSaveReportsTheRecordItRestamped(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := CodexStore{Dir: t.TempDir()}
	stored := storedOAuthAccount("founders@example.com", "stored", time.Now().Add(time.Hour))
	stored.OAuthCredentialOrigin = CodexOAuthOriginIsolatedServerLogin
	if err := store.SaveStored(stored); err != nil {
		t.Fatal(err)
	}
	older := storedOAuthAccount("founders@example.com", "older", time.Now().Add(30*time.Minute))
	if err := WriteActiveCodexAuth(older.Auth); err != nil {
		t.Fatal(err)
	}
	if _, saved, err := store.SyncActiveToStoreBeforeSave(nil); err != nil || saved {
		t.Fatalf("an older ~/.codex credential: saved = %v, err = %v; want nothing saved", saved, err)
	}

	interactive := storedOAuthAccount("founders@example.com", "interactive", time.Now().Add(2*time.Hour))
	if err := WriteActiveCodexAuth(interactive.Auth); err != nil {
		t.Fatal(err)
	}
	restamped, saved, err := store.SyncActiveToStoreBeforeSave(nil)
	if err != nil || !saved {
		t.Fatalf("saved = %v, err = %v", saved, err)
	}
	if restamped.Email != stored.Email || restamped.OAuthCredentialOrigin != CodexOAuthOriginInteractiveImport ||
		restamped.Auth.Tokens.RefreshToken != interactive.Auth.Tokens.RefreshToken {
		t.Fatalf("restamped = %s origin %q refresh %q", restamped.Email, restamped.OAuthCredentialOrigin, restamped.Auth.Tokens.RefreshToken)
	}
}

func TestSyncActiveToStoreBeforeSaveStopsBeforeCredentialMutation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := CodexStore{Dir: t.TempDir()}
	stored := storedOAuthAccount("founders@example.com", "stored", time.Now().Add(time.Hour))
	stored.OAuthCredentialOrigin = CodexOAuthOriginIsolatedServerLogin
	interactive := storedOAuthAccount("founders@example.com", "interactive", time.Now().Add(time.Hour))
	if err := store.SaveStored(stored); err != nil {
		t.Fatal(err)
	}
	if err := WriteActiveCodexAuth(interactive.Auth); err != nil {
		t.Fatal(err)
	}
	wantErr := errors.New("publish generation")
	_, _, err := store.SyncActiveToStoreBeforeSave(func() error { return wantErr })
	if !errors.Is(err, wantErr) {
		t.Fatalf("sync error = %v, want %v", err, wantErr)
	}
	got, found, err := store.FindStored(stored.Email)
	if err != nil || !found {
		t.Fatalf("stored account found = %v, err = %v", found, err)
	}
	if got.OAuthCredentialOrigin != CodexOAuthOriginIsolatedServerLogin {
		t.Fatalf("stored OAuth origin = %q, want isolated server login", got.OAuthCredentialOrigin)
	}
	if got.Auth.Tokens == nil || got.Auth.Tokens.RefreshToken != stored.Auth.Tokens.RefreshToken {
		t.Fatal("stored credential changed before publication")
	}
}

func TestRefreshStoredIfExpiredBeforeRefreshStopsBeforeTokenRedemption(t *testing.T) {
	store := CodexStore{Dir: t.TempDir()}
	account := storedOAuthAccount("founders@example.com", "expired", time.Now().Add(-time.Hour))
	if err := store.SaveStored(account); err != nil {
		t.Fatal(err)
	}
	requests := 0
	client := &http.Client{Transport: codexRoundTripFunc(func(*http.Request) (*http.Response, error) {
		requests++
		return nil, errors.New("token endpoint should not be called")
	})}
	wantErr := errors.New("publish generation")
	_, refreshed, err := store.RefreshStoredIfExpiredBeforeRefresh(
		context.Background(), client, account, func() error { return wantErr },
	)
	if !errors.Is(err, wantErr) {
		t.Fatalf("refresh error = %v, want %v", err, wantErr)
	}
	if refreshed {
		t.Fatal("refresh reported success despite publication failure")
	}
	if requests != 0 {
		t.Fatalf("token endpoint requests = %d, want zero", requests)
	}
	got, found, err := store.FindStored(account.Email)
	if err != nil || !found {
		t.Fatalf("stored account found = %v, err = %v", found, err)
	}
	if got.Auth.Tokens == nil || got.Auth.Tokens.RefreshToken != account.Auth.Tokens.RefreshToken {
		t.Fatal("stored credential changed before publication")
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

// A locally added API key must be stored against its provider. Storing one
// without a provider made every non-Codex key look like a Codex account, so it
// was selected for Codex and forwarded to the OpenAI upstream — the key's own
// provider was unreachable from the local CLI entirely.
func TestAddProviderAPIKeyScopesTheAccountToItsProvider(t *testing.T) {
	store := CodexStore{Dir: t.TempDir()}

	account, existed, err := store.AddProviderAPIKey(ProviderQwenToken, "tokenplan", "sk-sp-qwen-key")
	if err != nil {
		t.Fatalf("add failed: %v", err)
	}
	if existed {
		t.Fatal("a fresh account should not report as existing")
	}
	if account.Provider != ProviderQwenToken {
		t.Fatalf("Provider = %q, want qwen-token", account.Provider)
	}
	if account.Email != "qwen-token:tokenplan" {
		t.Fatalf("Email = %q, want the provider-prefixed identifier", account.Email)
	}

	// Codex keeps the historical apikey: prefix so existing accounts still
	// resolve.
	codex, _, err := store.AddProviderAPIKey(ProviderCodex, "work", "sk-openai-key")
	if err != nil {
		t.Fatalf("codex add failed: %v", err)
	}
	if codex.Email != "apikey:work" || codex.ProviderOrDefault() != ProviderCodex {
		t.Fatalf("codex account = %+v, want apikey:work on the codex provider", codex)
	}

	// An empty provider defaults to Codex, which is what AddAPIKey relies on.
	legacy, _, err := store.AddAPIKey("legacy", "sk-legacy")
	if err != nil {
		t.Fatalf("legacy add failed: %v", err)
	}
	if legacy.Email != "apikey:legacy" || legacy.ProviderOrDefault() != ProviderCodex {
		t.Fatalf("legacy account = %+v, want the codex shape", legacy)
	}

	// Two providers may share a label without colliding.
	other, _, err := store.AddProviderAPIKey(ProviderQwenAnthropic, "tokenplan", "sk-sp-qwen-key")
	if err != nil {
		t.Fatalf("second provider add failed: %v", err)
	}
	if other.Email == account.Email {
		t.Fatal("the same label under two providers must not collide")
	}
	stored, err := store.ListStored()
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 4 {
		t.Fatalf("stored %d accounts, want 4: %+v", len(stored), stored)
	}
}

// Only Codex guarantees an sk- prefix. Other providers issue their own formats,
// so requiring sk- there would reject valid keys — xAI's begin with xai-.
func TestAddProviderAPIKeyValidatesTheKeyPerProvider(t *testing.T) {
	store := CodexStore{Dir: t.TempDir()}

	if _, _, err := store.AddProviderAPIKey(ProviderCodex, "work", "not-an-sk-key"); err == nil {
		t.Fatal("a Codex key without the sk- prefix must be rejected")
	}
	if _, _, err := store.AddProviderAPIKey(ProviderCodex, "empty", "  "); err == nil || err.Error() != "API key is required" {
		t.Fatalf("empty Codex key error = %v, want missing-key error", err)
	}
	if _, _, err := store.AddProviderAPIKey(ProviderGrok, "grok", "xai-some-key"); err != nil {
		t.Fatalf("a provider with its own key format must be accepted: %v", err)
	}
	if _, _, err := store.AddProviderAPIKey(ProviderGrok, "empty", ""); err == nil {
		t.Fatal("an empty key must be rejected for every provider")
	}
	if _, _, err := store.AddProviderAPIKey(ProviderGrok, "", "xai-some-key"); err == nil {
		t.Fatal("a missing label must be rejected")
	}
}

// A key labelled "work" is another than one labelled "work-2" (found 2026-12-29).
func TestAKeyIsAddedBesideOneWithALongerLabel(t *testing.T) {
	store := CodexStore{Dir: t.TempDir()}
	for _, label := range []string{"work-2", "work"} {
		if _, existed, err := store.AddAPIKey(label, "sk-"+label); err != nil || existed {
			t.Fatalf("%s: it was there: %v, %v", label, existed, err)
		}
	}
	for _, label := range []string{"work-2", "work"} {
		if stored, _, err := store.FindStoredKey("apikey:" + label); err != nil || stored.Auth.OpenAIAPIKey != "sk-"+label {
			t.Errorf("%s has the key %q, %v", label, stored.Auth.OpenAIAPIKey, err)
		}
	}
}

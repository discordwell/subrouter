package claude

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"
)

func answering(status int, body string) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)),
			Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req,
		}, nil
	})}
}

func storedLoginEnd(t *testing.T, configDir string) int64 {
	t.Helper()
	var login struct {
		OAuth struct {
			End int64 `json:"refreshTokenExpiresAt"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal([]byte(readLogin(t, configDir)), &login); err != nil {
		t.Fatal(err)
	}
	return login.OAuth.End
}

// Claude Code writes the day a login ends into the credential at sign-in. A
// refresh that dropped it left nobody a warning before the account went dark.
func TestARefreshKeepsTheDayALoginEnds(t *testing.T) {
	const day = 24 * time.Hour
	signedIn := time.Now().Add(9 * day).UnixMilli()
	for name, tc := range map[string]struct {
		stored   int64
		answered string
		want     time.Duration
	}{
		"kept when the answer has none":          {stored: signedIn, want: 9 * day},
		"not moved by a refresh":                 {stored: signedIn, answered: `,"refresh_token_expires_in":2419200`, want: 9 * day},
		"learned from the answer when unknown":   {answered: `,"refresh_token_expires_in":604800`, want: 7 * day},
		"an answer of another type is left":      {answered: `,"refresh_token_expires_in":"soon"`},
		"still unknown when nobody ever says it": {},
	} {
		t.Run(name, func(t *testing.T) {
			store, profile, configDir := dueProfile(t)
			if err := store.ImportProfileCredential("work", CredentialInfo{
				AccessToken: "old-access", RefreshToken: "old-refresh",
				ExpiresAt: time.Now().Add(30 * time.Second).UnixMilli(), RefreshTokenExpiresAt: tc.stored,
			}); err != nil {
				t.Fatal(err)
			}
			client := answering(http.StatusOK, `{"access_token":"new-access","refresh_token":"new-refresh","expires_in":28800`+tc.answered+`}`)
			account, refreshed, err := store.RefreshCredentialIfExpired(context.Background(), client, profile)
			if err != nil || !refreshed || account.Token != "new-access" {
				t.Fatalf("refresh: %q, %v, %v", account.Token, refreshed, err)
			}
			got := storedLoginEnd(t, configDir)
			if tc.want == 0 {
				if got != 0 {
					t.Fatalf("a login end nobody named was stored: %d", got)
				}
				return
			}
			if off := time.Until(time.UnixMilli(got)) - tc.want; off < -time.Minute || off > time.Minute {
				t.Fatalf("stored login end is %s from now, want %s", time.Until(time.UnixMilli(got)), tc.want)
			}
		})
	}
}

func TestALoginEndIsSaidFromFiveDaysBefore(t *testing.T) {
	by := time.Date(2026, 12, 28, 11, 0, 0, 0, time.UTC)
	from := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		now  time.Time
		soon bool
	}{
		{from.Add(-5*24*time.Hour - time.Minute), false},
		{from.Add(-5*24*time.Hour + time.Minute), true},
		{by.Add(24 * time.Hour), true},
	} {
		if got := LoginEndsSoon(by, tc.now); got != tc.soon {
			t.Errorf("at %s: soon = %v, want %v", tc.now, got, tc.soon)
		}
	}
	if LoginEndsSoon(time.Time{}, by) {
		t.Error("a login with no known end is said to end soon")
	}
	if got := LoginEndWords(by); got != "login ends between 2026-12-25 and 2026-12-28" {
		t.Errorf("words = %q", got)
	}
}

// The line that lets loginEndsEarlyBy be corrected.
func TestAnEndedLoginSaysHowFarItWasFromItsDate(t *testing.T) {
	var logs strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	store, profile, _ := dueProfile(t)
	if err := store.ImportProfileCredential("work", CredentialInfo{
		AccessToken: "old-access", RefreshToken: "old-refresh",
		ExpiresAt: time.Now().UnixMilli(), RefreshTokenExpiresAt: time.Now().Add(31 * time.Hour).UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	client := answering(http.StatusBadRequest, `{"error":"invalid_grant","error_description":"Refresh token expired"}`)
	if _, _, err := store.RefreshCredentialIfExpired(context.Background(), client, profile); err == nil || !strings.Contains(err.Error(), "invalid_grant") {
		t.Fatalf("err = %v, want the provider's refusal", err)
	}
	if got := logs.String(); !strings.Contains(got, "Claude login ended") || !strings.Contains(got, "hours_before_its_date=31") || strings.Contains(got, "old-refresh") {
		t.Fatalf("log = %s", got)
	}
}

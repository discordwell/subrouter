package grok

import (
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type roundTrip func(*http.Request) string

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(f(r))), Request: r}, nil
}

// xAI's own page says where a login is made and renewed. Whatever it says, a login goes to x.ai by https
// and nowhere else, and it is shown by the address of whoever signed in, which sr rm takes too.
func TestAGrokLoginGoesToXAIAlone(t *testing.T) {
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	synctest.Test(t, goesToXAIAlone)
}

func goesToXAIAlone(t *testing.T) {
	const device, token = "https://auth.x.ai/device", "https://x.ai/token"
	for _, c := range []struct {
		device, token string
		good          bool
	}{
		{"https://evil.example/device", token, false},
		{device, "https://evil.example/token", false},
		{device, "https://auth.x.ai.evil.example/token", false},
		{device, "https://evilx.ai/token", false},
		{device, "http://auth.x.ai/token", false},
		{device, "", false},
		{device, token, true},
	} {
		discoveryCache = nil // it is asked once in the life of a process
		var asked []string
		client := &http.Client{Transport: roundTrip(func(r *http.Request) string {
			if r.Method == http.MethodGet {
				return `{"device_authorization_endpoint":"` + c.device + `","token_endpoint":"` + c.token + `"}`
			}
			asked = append(asked, r.URL.String())
			if len(asked) == 1 {
				return `{"device_code":"d","user_code":"u","verification_uri":"v","interval":1}`
			}
			return `{"access_token":"a","refresh_token":"r","expires_in":3600,"id_token":"e30.` + base64.RawURLEncoding.EncodeToString([]byte(`{"email":"me@example.com"}`)) + `."}`
		})}
		login, err := DefaultStore().Authorize(t.Context(), client, io.Discard)
		if !c.good {
			if err == nil || len(asked) != 0 {
				t.Errorf("%s and %s: a sign-in goes to %q (%v)", c.device, c.token, asked, err)
			}
			continue
		}
		if err != nil || strings.Join(asked, " ") != device+" "+token {
			t.Fatalf("a sign-in went to %q (%v)", asked, err)
		}
		if _, err := DefaultStore().SaveCredential(login); err != nil {
			t.Fatal(err)
		}
		if all, err := DefaultStore().ListAccounts(t.Context()); err != nil || len(all) != 1 || all[0].Email != "me@example.com" || !strings.Contains(all[0].Label, "me@example.com") {
			t.Errorf("shown as %+v (%v)", all, err)
		}
		login.ExpiresAt = time.Now().Add(-time.Minute)
		if _, err := DefaultStore().SaveCredential(login); err == nil {
			t.Error("a login that has ended takes the place of the one that serves")
		}
	}
}

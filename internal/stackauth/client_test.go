package stackauth

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

type roundTrip func(*http.Request) *http.Response

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }

// A person's refresh token goes to the server that he named, and to none that this one names.
func TestATenantIsAskedForAtOneAddress(t *testing.T) {
	var asked []string
	client := &http.Client{Transport: roundTrip(func(r *http.Request) *http.Response {
		asked = append(asked, r.URL.Host+" "+r.Header.Get("X-Stack-Refresh-Token"))
		return &http.Response{StatusCode: http.StatusTemporaryRedirect, Header: http.Header{"Location": {"https://elsewhere.example"}}, Body: http.NoBody, Request: r}
	})}
	_, err := ExchangeTenant(t.Context(), client, "https://server.example", "access", "refresh", "team", "Acme")
	if err == nil || !slices.Equal(asked, []string{"server.example refresh"}) {
		t.Errorf("asked %q (%v)", asked, err)
	}
}

// What somebody reads when cmux.com signs nobody in, or says nothing of where: an error at once, and no name of the service behind it
// where he can only wait.
func TestAPageThatSignsNobodyInIsExplained(t *testing.T) {
	for status, body := range map[int]string{200: `{"version":1}`, 503: `{"error":"cli_auth_unavailable"}`} {
		client := &http.Client{Transport: roundTrip(func(r *http.Request) *http.Response {
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: r}
		})}
		if _, err := FetchPublicConfig(t.Context(), client, "https://server.example"); err == nil || status == 503 && (strings.Contains(err.Error(), "Stack") || !strings.Contains(err.Error(), "later")) {
			t.Errorf("%d %s: he reads %v", status, body, err)
		}
	}
}

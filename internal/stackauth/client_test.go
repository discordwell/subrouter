package stackauth

import (
	"net/http"
	"slices"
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

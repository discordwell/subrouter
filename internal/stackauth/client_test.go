package stackauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAPublicConfigThatIsNoneIsExplained(t *testing.T) {
	for _, row := range []struct {
		status    int
		body, say string
	}{
		{status: http.StatusOK, body: `{"version":1}`, say: "is missing"},
		{status: http.StatusServiceUnavailable, body: `{"error":"cli_auth_unavailable"}`, say: "cmux.com login is temporarily unavailable"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(row.status)
			_, _ = w.Write([]byte(row.body))
		}))
		_, err := FetchPublicConfig(context.Background(), server.Client(), server.URL)
		server.Close()
		if err == nil || !strings.Contains(err.Error(), row.say) || row.status != http.StatusOK && strings.Contains(err.Error(), "Stack") {
			t.Errorf("%d %s: %v, want %q, and no name of the provider behind it where people read it", row.status, row.body, err, row.say)
		}
	}
}

func TestExchangeTenantDoesNotForwardRefreshTokenAcrossRedirects(t *testing.T) {
	var leakedRefreshToken string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakedRefreshToken = r.Header.Get("X-Stack-Refresh-Token")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tenantId": "team-1", "tenantName": "Acme",
			"tenantKey":    "srt_0123456789abcdef0123456789abcdef",
			"proxyUrl":     serverURL(r) + "/t/srt_0123456789abcdef0123456789abcdef",
			"capabilities": []string{"use"},
		})
	}))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()

	_, err := ExchangeTenant(
		context.Background(), redirect.Client(), redirect.URL,
		"access", "refresh", "team-1", "Acme",
	)
	if err == nil {
		t.Fatal("cross-origin redirect unexpectedly succeeded")
	}
	if leakedRefreshToken != "" {
		t.Fatal("refresh token was forwarded to the redirect target")
	}
}

func serverURL(r *http.Request) string {
	return "http://" + r.Host
}

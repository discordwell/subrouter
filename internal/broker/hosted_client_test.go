package broker

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHostedClientUsesTenantScopedUsageStatus(t *testing.T) {
	key := "srt_0123456789abcdef0123456789abcdef"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/t/"+key+"/_subrouter/usage-status" {
			http.Error(w, "unexpected path", http.StatusBadRequest)
			return
		}
		// Fork: the plain cached read. ?refresh=1 forces a live sweep, which
		// refreshes every account's token (PATCHES §44).
		if r.URL.RawQuery != "" {
			http.Error(w, "unexpected query "+r.URL.RawQuery, http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`[{"id":"user@example.com"}]`))
	}))
	defer server.Close()
	client := NewClient(Config{
		Version: 1, BaseURL: DefaultBaseURL,
		AccessToken: "access", RefreshToken: "refresh",
		TeamID: "team", CredentialSource: CredentialSourceHosted,
		HostedURL: server.URL, TenantKey: key,
	})
	client.HTTPClient = server.Client()
	var rows []struct{ ID string }
	if err := client.UsageStatus(t.Context(), &rows); err != nil || len(rows) != 1 || rows[0].ID != "user@example.com" {
		t.Fatalf("usage status = %+v, %v", rows, err)
	}
}

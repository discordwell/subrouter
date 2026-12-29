package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/selectacct"
)

// codexVisibilityServer is a two-account Codex pool whose account IDs are
// emails, so the tests can assert no email leaks into the payloads.
func codexVisibilityServer(t *testing.T, failToken func(string) bool, failover bool) (Server, *httptest.Server) {
	t.Helper()
	poolURL, _ := codexCapacityPool(t, func(token, _ string, _ int) bool { return failToken(token) })
	server := codexOverloadServer(t, poolURL, 2, failover)
	if !failover {
		// With the failover off the fork waits a capacity failure out on the
		// session's account (the stay ladder, PATCHES §27; upstream's tests
		// opt out with its #505 retry-policy header instead). A disabled
		// config with fast gaps bounds that wait for the test.
		server.CodexOverloadFailover = &CodexOverloadFailoverConfig{}
	}
	fastCapacityGaps(server.CodexOverloadFailover, 5*time.Millisecond)
	server.Accounts[0].ID, server.Accounts[0].Email = "alice@example.com", "alice@example.com"
	server.Accounts[1].ID, server.Accounts[1].Email = "bob@example.com", "bob@example.com"
	server.SchedulerRef = selectacct.NewSchedulerRef(server.Scheduler)
	server.AdminToken = "visibility-admin"
	if _, err := server.Sessions.Put("codex", "session-visibility", "alice@example.com", ""); err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(server.Handler())
	t.Cleanup(proxy.Close)
	return server, proxy
}

func codexVisibilityPost(t *testing.T, proxyURL string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, proxyURL+"/responses",
		strings.NewReader(`{"model":"gpt-6-astra","session_id":"session-visibility","input":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(response.Body)
	_ = response.Body.Close()
	return response
}

// A capacity failure that outlasts every retry reaches the client labeled, and
// tells it to come back within a minute, with the failover on or off.
func TestCodexCapacityExhaustionIsLabeled(t *testing.T) {
	for _, failover := range []bool{true, false} {
		server, proxy := codexVisibilityServer(t, func(string) bool { return true }, failover)
		header := codexVisibilityPost(t, proxy.URL).Header
		seconds, err := strconv.Atoi(header.Get("Retry-After"))
		if header.Get(subrouterReasonHeader) != "model_capacity" || err != nil || seconds < 1 || seconds > 60 {
			t.Errorf("failover %v: %v, want model_capacity and a Retry-After within a minute", failover, header)
		}
		// The traffic page counts what was tried, and names no account.
		ask, _ := http.NewRequest(http.MethodGet, proxy.URL+"/_subrouter/traffic", nil)
		ask.Header.Set("Authorization", "Bearer "+server.AdminToken)
		response, err := http.DefaultClient.Do(ask)
		if err != nil {
			t.Fatal(err)
		}
		page, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		var traffic struct {
			Codex codexCapacityTraffic `json:"codex_capacity"`
		}
		if err := json.Unmarshal(page, &traffic); err != nil || strings.Contains(string(page), "@example.com") {
			t.Fatalf("%v: %s", err, page)
		}
		did := traffic.Codex.Counters
		if did["exhausted"] != 1 || did["same_account_retries"] == 0 || (did["account_switches"] > 0) != failover || (did["marks"] > 0) != failover || (len(traffic.Codex.Marks) == 2) != failover {
			t.Errorf("failover %v: the page says %+v", failover, traffic.Codex)
		}
	}
}

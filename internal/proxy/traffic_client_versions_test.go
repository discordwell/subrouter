package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// A request through the proxy is counted under its client version in
// /_subrouter/traffic, and the header never reaches the upstream provider.
func TestProxyCountsClientVersionAndStripsItUpstream(t *testing.T) {
	leaked := make(chan string, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked <- r.Header.Get(ClientVersionHeader)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	defer upstream.Close()
	upstreamURL, _ := url.Parse(upstream.URL)
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{{
			ID: "codex-a", AuthMode: accounts.AuthModeOAuth, Token: "token-a", AccountID: "acct-a",
		}},
		Sessions:     store,
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1 << 20,
		Traffic:      NewTrafficStats(time.Now()),
	}.Handler()
	subrouter := httptest.NewServer(handler)
	defer subrouter.Close()

	for _, version := range []string{"v0.1.174", "v0.1.174", ""} {
		request, _ := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/responses", strings.NewReader(`{"model":"gpt-5-codex","input":"hi"}`))
		request.Header.Set("Content-Type", "application/json")
		if version != "" {
			request.Header.Set(ClientVersionHeader, version)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if got := <-leaked; got != "" {
			t.Fatalf("%s leaked upstream: %q", ClientVersionHeader, got)
		}
	}

	response, err := http.Get(subrouter.URL + "/_subrouter/traffic")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var body struct {
		ClientVersions map[string]uint64 `json:"client_versions"`
	}
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if len(body.ClientVersions) != 2 || body.ClientVersions["v0.1.174"] != 2 || body.ClientVersions["unknown"] != 1 {
		t.Fatalf("client_versions = %v, want v0.1.174:2 unknown:1", body.ClientVersions)
	}
}

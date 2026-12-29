package proxy

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/selectacct"
)

func mustURL(t testing.TB, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func forwardRequest(t *testing.T, method, path string, body []byte) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	return req
}

// What a box is told of a turn. It derives the provider from the agent type and not from the
// path, and defaults to Codex: a Claude turn without it came back "no accounts available" while
// the Claude pool sat idle. It takes the turn on an account of its own, so neither a credential
// of this machine nor an account that the client names crosses. The hop keeps two daemons that
// point at each other from asking for ever.
func TestWhatABoxIsToldOfATurn(t *testing.T) {
	r := forwardRequest(t, http.MethodPost, "/v1/messages", []byte(`{}`))
	kept := []string{"Authorization", "X-Api-Key", "X-Subrouter-Account", "X-Subrouter-Account-ID", "X-Subrouter-Preferred-Account-ID", remotePoolTargetAccountHeader}
	for _, name := range kept {
		r.Header.Set(name, "mine")
	}
	got := Server{}.questionFor(r, "claude", "sess-abc", "claude-opus-5-6", nil).Header
	for name, want := range map[string]string{"X-Subrouter-Agent": "claude", "X-Subrouter-Session": "sess-abc", "X-Subrouter-Model": "claude-opus-5-6", remotePoolHopHeader: "1"} {
		if got.Get(name) != want {
			t.Errorf("%s = %q, want %q", name, got.Get(name), want)
		}
	}
	for _, name := range kept {
		if got.Get(name) != "" {
			t.Errorf("%s = %q crossed", name, got.Get(name))
		}
	}
	// The box sees this machine's token, so it is told whose turn it is: the client's own
	// name, else that of the token it came with (PATCHES §166).
	for _, c := range []struct {
		own    string
		caller requestCaller
		want   string
	}{
		{"", requestCaller{label: "sandbox", role: accesstoken.RoleMembership}, "sandbox"},
		{"ci-runner", requestCaller{label: "sandbox", role: accesstoken.RoleMembership}, "ci-runner"},
		{"", requestCaller{label: callerOpen}, ""},
	} {
		r := forwardRequest(t, http.MethodPost, "/v1/messages", []byte(`{}`))
		if c.own != "" {
			r.Header.Set(ClientNameHeader, c.own)
		}
		if got := (Server{}).questionFor(withRequestCaller(r, c.caller), "claude", "s", "", nil).Header.Get(ClientNameHeader); got != c.want {
			t.Errorf("a turn of %+v that calls itself %q: the box reads the client %q, want %q", c.caller, c.own, got, c.want)
		}
	}
}

// A machine that takes only turns with a lease has lent an account of its own to each. When that one is spent the turn goes to no
// box, which knows nothing of the lease and would serve it from the owner's accounts. The other machine here shows that the box
// would.
func TestALeasedTurnGoesToNoBox(t *testing.T) {
	for _, onlyLeases := range []bool{true, false} {
		box, leases := newContractBox(t, eligibleBoxAccount("theirs")), newSessionLeaseStore()
		lease, err := leases.put(sessionLease{ScopeKey: "s", SessionKey: "chat", Agent: "claude", Provider: accounts.ProviderClaude, AccountID: "one@example.com", AuthMode: accounts.AuthModeOAuth, Model: "claude-opus-5-5"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		server, _, _ := opusPoolServer(t, 1, 1)
		server.sessionLeases, server.RequireSessionLease, server.PeerSet = leases, onlyLeases, boxes(box.pool)
		server.SchedulerRef.Set(selectacct.NewScheduler([]selectacct.Score{{AccountID: "one@example.com", Provider: accounts.ProviderClaude}, {AccountID: "two@example.com", Provider: accounts.ProviderClaude}}))
		server.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) { return opusRejected429(), nil })
		r, client := opusHandlerRequest(t, "chat", `{"model":"claude-opus-5-5","messages":[]}`), httptest.NewRecorder()
		r.Header = http.Header{"Content-Type": {"application/json"}, "Authorization": {"Bearer " + lease.Token}}
		server.Handler().ServeHTTP(client, r)
		if served := client.Code == http.StatusOK; served == onlyLeases || (len(box.seen()) > 0) == onlyLeases {
			t.Errorf("only leases: %v. %d %s, and the box saw %+v", onlyLeases, client.Code, client.Body, box.seen())
		}
	}
}

// The pages of a box have one reader, which several pages here share. While a box is down it is asked once in a while and not
// by every turn, each of which would wait for it.
func TestAFailingPeerIsFetchedOncePerTTL(t *testing.T) {
	var asked atomic.Int32
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		http.Error(w, "down for maintenance", http.StatusInternalServerError)
	}))
	defer box.Close()
	pool := boxOf(config.Box{Address: box.URL})
	for range 5 {
		if page := pool.usageForDecision(time.Now().Add(250 * time.Millisecond)); len(page.Body) != 0 {
			t.Fatalf("a box that is down has a page: %q", page.Body)
		}
	}
	if n := asked.Load(); n != 1 {
		t.Errorf("five looks asked the box %d times", n)
	}
}

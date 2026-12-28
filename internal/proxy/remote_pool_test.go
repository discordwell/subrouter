package proxy

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/discordwell/subrouter/internal/accesstoken"
)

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

// Which turns may go to a box at all: whose subscription is spent is a policy question, a
// broker's lease is of this machine alone, and what came from another daemon is served here or
// refused.
func TestWhichTurnsMayGoToABox(t *testing.T) {
	open := Server{RemotePool: NewRemotePool("http://box.example:31415", "", "100.64.10.3")}
	leased := open
	leased.RequireSessionLease = true
	for name, c := range map[string]struct {
		server Server
		from   string
		hop    string
		want   bool
	}{
		"a caller on the list":        {open, "100.64.10.3:51000", "", true},
		"one that is not":             {open, "100.64.10.5:51000", "", false},
		"no box":                      {Server{}, "100.64.10.3:51000", "", false},
		"a machine that takes leases": {leased, "100.64.10.3:51000", "", false},
		"a turn of another daemon":    {open, "100.64.10.3:51000", "1", false},
	} {
		r := forwardRequest(t, http.MethodPost, "/v1/messages", []byte(`{}`))
		r.RemoteAddr = c.from
		r.Header.Set(remotePoolHopHeader, c.hop)
		if got := c.server.peerForwardingAllowed(r) && len(c.server.frontBoxes(r)) > 0; got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

func TestNewRemotePoolConfigParsing(t *testing.T) {
	if pool := NewRemotePool("", "", ""); pool != nil {
		t.Fatal("empty config must disable the feature")
	}
	if pool := NewRemotePool("not a url", "", ""); pool != nil {
		t.Fatal("unparseable config must disable the feature")
	}
	if pool := NewRemotePool("http://box.example:31415/", "", ""); pool == nil {
		t.Fatal("a valid peer must be accepted")
	} else if pool.URL.Path != "" {
		t.Fatalf("trailing slash must be trimmed, got path %q", pool.URL.Path)
	}
	// Loopback is intentionally permitted: two daemons on one host with
	// different ports are legitimate, and a genuine self-target terminates via
	// the hop guard rather than being rejected here. See the constructor.
	if pool := NewRemotePool("http://127.0.0.1:31999", "", ""); pool == nil {
		t.Fatal("loopback peers must be allowed; the hop counter handles loops")
	}
}

// Whose subscription gets spent is a policy question. On a shared box an
// unrestricted peer quietly turns one person's personal accounts into everyone
// else's overflow capacity.
func TestRemotePoolSourceFilter(t *testing.T) {
	for _, tc := range []struct {
		name, allow, from string
		want              bool
	}{
		{"open by default", "", "100.99.99.99", true},
		{"explicit star is open", "*", "100.99.99.99", true},
		{"single ip allowed", "100.64.10.3", "100.64.10.3", true},
		{"single ip blocks others", "100.64.10.3", "100.64.10.5", false},
		{"cidr allowed", "100.64.10.0/30", "100.64.10.3", true},
		{"cidr blocks outside", "100.64.10.0/30", "100.64.10.5", false},
		{"list matches second", "10.0.0.1,100.64.10.3", "100.64.10.3", true},
		// A source we cannot parse cannot be shown to be permitted, and this
		// gate guards someone's subscription.
		{"unparseable source fails closed", "100.64.10.3", "not-an-ip", false},
		{"unparseable source still open when unfiltered", "", "not-an-ip", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := NewRemotePool("http://box.example:31415", "", tc.allow)
			if pool == nil {
				t.Fatal("pool must be configured")
			}
			if got := pool.allows(tc.from); got != tc.want {
				t.Fatalf("allows(%q) with allow=%q = %v, want %v", tc.from, tc.allow, got, tc.want)
			}
		})
	}

	// A malformed entry must not silently widen the filter to everything.
	pool := NewRemotePool("http://box.example:31415", "", "garbage,100.64.10.3")
	if pool.allows("100.64.10.5") {
		t.Fatal("a malformed entry must not open the filter")
	}
	if !pool.allows("100.64.10.3") {
		t.Fatal("the valid entry must still apply")
	}
}

// replayablePostRetryTransport wraps usageLimitRetryTransport on the OUTSIDE, so
// one network blip replays the whole RoundTrip on the same transport value.
// Without this guard a single client request could burn several forwards.
func TestRemotePoolStageRunsAtMostOnce(t *testing.T) {
	calls := 0
	var mu sync.Mutex
	stage := onceRemotePoolStage(func(string) (*http.Response, bool) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}, true
	})
	if _, ok := stage("max_attempts"); !ok {
		t.Fatal("first call must run")
	}
	if _, ok := stage("max_attempts"); ok {
		t.Fatal("second call must decline")
	}
	if calls != 1 {
		t.Fatalf("stage ran %d times, want 1", calls)
	}
}

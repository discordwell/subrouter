package main

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func withSRClientName(t *testing.T, name string) {
	t.Helper()
	previous := srClientName
	srClientName, srClientVersion = func() string { return name }, func() string { return "v0.3.1" }
	t.Cleanup(func() { srClientName, srClientVersion = previous, func() string { return "" } })
}

// The daemon counts tokens by the machine that a request names, and requests by the
// build of sr. So every launch names both, and a relay keeps a tool's own name for the
// machine when it is one.
func TestEveryLaunchNamesItsMachine(t *testing.T) {
	withSRClientName(t, "leos-mbp")
	settings, err := proxyClaudeLaunchSettings("http://127.0.0.1:1/v1", "token", t.TempDir(), "", "", "")
	if want := `X-Subrouter-Agent: claude\nX-Subrouter-Client: leos-mbp\nX-Subrouter-Client-Version: v0.3.1`; err != nil || !strings.Contains(string(settings), want) {
		t.Errorf("Claude Code gets %s (%v)", settings, err)
	}
	if got := codexSubrouterHeaders("", "", ""); got != `{"X-Subrouter-Agent"="codex","X-Subrouter-Client"="leos-mbp","X-Subrouter-Client-Version"="v0.3.1"}` {
		t.Errorf("Codex gets %s", got)
	}

	seen := make(chan http.Header, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) { seen <- request.Header }))
	defer upstream.Close()
	relay, err := startNativeProxyRelay(upstream.URL, kimiNativeProxy, "session", "router-token", "")
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	for sent, want := range map[string]string{"": "leos-mbp", "tool-supplied": "tool-supplied", "bad value!": "leos-mbp"} {
		request, err := http.NewRequest(http.MethodPost, relay.URL()+"/kimi/v1/messages", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set(clientNameHeader, sent)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		got := <-seen
		if named := append(got.Values(clientNameHeader), got.Values(clientVersionHeader)...); !slices.Equal(named, []string{want, "v0.3.1"}) {
			t.Errorf("a tool that says %q: the daemon hears of %q, want %q and v0.3.1", sent, named, want)
		}
	}
}

func TestShortClientHostName(t *testing.T) {
	for host, want := range map[string]string{
		"Leos-MacBook-Pro.local": "Leos-MacBook-Pro",
		"build-01.example.com":   "build-01",
		"plain":                  "plain",
		"has space.local":        "",
		"":                       "",
		strings.Repeat("h", 80):  "",
		"trailing-dot.example.":  "trailing-dot",
	} {
		if got := shortClientHostName(host); got != want {
			t.Errorf("shortClientHostName(%q) = %q, want %q", host, got, want)
		}
	}
	for given, used := range map[string]bool{"ci-runner-7": true, "not valid!": false} {
		t.Setenv(clientNameEnv, given)
		if got := defaultSRClientName(); (got == given) != used {
			t.Errorf("%s=%q gives %q, want it used: %v", clientNameEnv, given, got, used)
		}
	}
}

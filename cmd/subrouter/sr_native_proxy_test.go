package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
)

// A relay stands between an agent and the pool. What goes on is the turn, under
// the pool's own token, account and session; what the agent holds of the person's
// logins stays behind, and the agent never sees the pool's token.
func TestAProxyRelaySendsOnlyTheTurn(t *testing.T) {
	seen := make(chan *http.Request, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) { seen <- request }))
	defer upstream.Close()
	for name, tc := range map[string]struct {
		start      func() (*nativeProxyRelay, error)
		path, want string
		headers    map[string]string
	}{
		"kimi, behind a tenant": {
			func() (*nativeProxyRelay, error) {
				return startNativeProxyRelay(upstream.URL+"/t/srt_test", kimiNativeProxy, "its-session", "the-pools-token", "")
			}, "/kimi/v1/messages?stream=1", "/t/srt_test/kimi/v1/messages?stream=1",
			map[string]string{"X-Subrouter-Agent": "kimi", "X-Subrouter-Session": "its-session", "X-Subrouter-Account-Id": ""},
		},
		"qwen, pinned": {
			func() (*nativeProxyRelay, error) {
				return startNativeProxyRelay(upstream.URL, qwenNativeProxy, "its-session", "the-pools-token", "qwen-token:work")
			}, "/qwen-token/v1/chat/completions", "/qwen-token/v1/chat/completions",
			map[string]string{"X-Subrouter-Agent": "qwen-token", "X-Subrouter-Session": "its-session", "X-Subrouter-Account-Id": "qwen-token:work"},
		},
		"claude, whose own session decides": {
			func() (*nativeProxyRelay, error) {
				return startLocalProxyRelay(upstream.URL, "v1", "claude", "", "the-pools-token", "")
			}, "/v1/messages", "/v1/messages",
			map[string]string{"X-Subrouter-Session": "", "X-Subrouter-Account-Id": ""},
		},
	} {
		t.Run(name, func(t *testing.T) {
			relay, err := tc.start()
			if err != nil {
				t.Fatal(err)
			}
			defer relay.Close()
			given := "Bearer local-vendor-secret"
			if key := relay.Credential(); key != "" {
				given = "Bearer " + key
			}
			if strings.Contains(given+relay.URL(), "the-pools-token") {
				t.Fatal("the agent is given the pool's token")
			}
			request, err := http.NewRequest(http.MethodPost, relay.URL()+tc.path, strings.NewReader(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			secrets := []string{"X-Api-Key", "Cookie", "Openai-Organization", "Openai-Project", "X-Subrouter-Account"}
			for _, header := range secrets {
				request.Header.Set(header, "local-secret")
			}
			request.Header.Set("Authorization", given)
			request.Header.Set("X-Subrouter-Account-ID", "untrusted-pin")
			request.Header.Set("X-Claude-Session-ID", "the-agents-own")
			// A header named here would be taken out on the way, ours too.
			request.Header.Set("Connection", "X-Subrouter-Agent, X-Subrouter-Session, X-Subrouter-Account-ID")
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			_ = response.Body.Close()
			if response.StatusCode != http.StatusOK {
				t.Fatalf("the relay answers %s", response.Status)
			}
			got := <-seen
			if got.URL.String() != tc.want || got.Host != strings.TrimPrefix(upstream.URL, "http://") {
				t.Errorf("it went to %s%s, want %s", got.Host, got.URL, tc.want)
			}
			tc.headers["Authorization"], tc.headers["X-Claude-Session-Id"] = "Bearer the-pools-token", "the-agents-own"
			for _, header := range append(secrets, "Connection") {
				tc.headers[header] = ""
			}
			for header, want := range tc.headers {
				if got.Header.Get(header) != want {
					t.Errorf("%s: %q, want %q", header, got.Header.Get(header), want)
				}
			}
			relay.Close()
			if response, err := http.Post(relay.URL()+tc.path, "application/json", strings.NewReader(`{}`)); err == nil {
				_ = response.Body.Close()
				t.Error("a closed relay still answers")
			}
		})
	}
	if _, err := startNativeProxyRelay(upstream.URL, qwenNativeProxy, "its-session", "the-pools-token", "bad\r\nX-Injected: yes"); err == nil {
		t.Error("an account that would add a header was taken")
	}
	if transport, err := nativeProxyRelayTransport("https://router.example.test/t/opaque"); err != nil || transport.Proxy != nil {
		t.Errorf("the relay asks the shell's HTTPS_PROXY for the way (%v)", err)
	}
}

// Nothing but the agent's own route goes through its relay, however it is asked.
func TestAProxyRelayRefusesEveryOtherWay(t *testing.T) {
	seen := make(chan *http.Request, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) { seen <- request }))
	defer upstream.Close()
	relay, err := startNativeProxyRelay(upstream.URL, kimiNativeProxy, "its-session", "the-pools-token", "")
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	guard, err := nativeProxyLoopbackGuardURL(relay.URL())
	if err != nil {
		t.Fatal(err)
	}
	guardURL, err := url.Parse(guard)
	if err != nil {
		t.Fatal(err)
	}
	relayURL, err := url.Parse(relay.URL())
	if err != nil {
		t.Fatal(err)
	}
	asProxy := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(guardURL)}}
	for name, tc := range map[string]struct {
		client      *http.Client
		method, url string
	}{
		"as a proxy, to itself":     {asProxy, http.MethodPost, relay.URL() + "/kimi/v1/messages"},
		"as a proxy, elsewhere":     {asProxy, http.MethodGet, "http://outside.example.test" + relayURL.Path + "/kimi/v1/messages"},
		"CONNECT":                   {http.DefaultClient, http.MethodConnect, relay.URL() + "/kimi/v1/messages"},
		"without its key":           {http.DefaultClient, http.MethodGet, "http://" + relay.listener.Addr().String() + "/kimi/v1/messages"},
		"the pool's own pages":      {http.DefaultClient, http.MethodGet, relay.URL() + "/_subrouter/accounts"},
		"another provider's models": {http.DefaultClient, http.MethodGet, relay.URL() + "/qwen-token/v1/chat/completions"},
	} {
		request, err := http.NewRequest(tc.method, tc.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := tc.client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %s", name, response.Status)
		}
		select {
		case leaked := <-seen:
			t.Errorf("%s: it reached the pool at %s", name, leaked.URL)
		default:
		}
	}
}

func TestParseNativeProxyLaunchArgsOwnsOnlyLeadingAccountOption(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		selector   string
		picker     bool
		vendorArgs []string
		wantErr    string
	}{
		{name: "pooled", args: []string{"--model", "x"}, vendorArgs: []string{"--model", "x"}},
		{name: "pin separate", args: []string{"--account", "work", "--model", "x"}, selector: "work", vendorArgs: []string{"--model", "x"}},
		{name: "pin equals with delimiter", args: []string{"--account=work", "--", "--account", "vendor"}, selector: "work", vendorArgs: []string{"--account", "vendor"}},
		{name: "picker", args: []string{"--account"}, picker: true},
		{name: "picker with delimiter", args: []string{"--account", "--", "prompt"}, picker: true, vendorArgs: []string{"prompt"}},
		{name: "delimiter makes account vendor owned", args: []string{"--", "--account", "vendor"}, vendorArgs: []string{"--account", "vendor"}},
		{name: "first vendor arg ends parsing", args: []string{"--model", "x", "--account", "vendor"}, vendorArgs: []string{"--model", "x", "--account", "vendor"}},
		{name: "empty equals", args: []string{"--account="}, wantErr: "non-empty"},
		{name: "missing selector", args: []string{"--account", "--model"}, wantErr: "requires an account selector"},
		{name: "duplicate", args: []string{"--account", "work", "--account=other"}, wantErr: "only once"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			options, vendorArgs, err := parseNativeProxyLaunchArgs(test.args)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("error = %v, want %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if options.accountSelector != test.selector || options.pickPinnedAccount != test.picker || !reflect.DeepEqual(vendorArgs, test.vendorArgs) {
				t.Fatalf("parsed = %+v, %q; want selector=%q picker=%t args=%q", options, vendorArgs, test.selector, test.picker, test.vendorArgs)
			}
		})
	}
}

func TestNativeProxyAccountSelectionIsProviderScopedAndFailsClosed(t *testing.T) {
	inventory := []proxy.AccountStatus{
		{ID: "kimi-subscription:work", Label: "Work", Email: "member@example.test", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth},
		{ID: "kimi:metered", Label: "Metered", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey},
		{ID: "kimi-subscription:collision", Label: "kimi:metered", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth},
		{ID: "kimi-code", Label: "Direct CLI", Source: "kimi-code credentials file", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth},
		{ID: "qwen-token:large", Label: "Large", Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey},
		{ID: "qwen-token:larger", Label: "Larger", Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey},
	}
	for selector, want := range map[string]string{
		"WORK":                "kimi-subscription:work",
		"member@example.test": "kimi-subscription:work",
		"metered":             "kimi:metered",
	} {
		got, err := resolveNativeProxyAccountSelector(kimiNativeProxy, inventory, selector)
		if err != nil || got != want {
			t.Fatalf("resolve Kimi %q = %q, %v; want %q", selector, got, err, want)
		}
	}
	if got, err := resolveNativeProxyAccountSelector(qwenNativeProxy, inventory, "large"); err != nil || got != "qwen-token:large" {
		t.Fatalf("resolve Qwen prefix-stripped ID = %q, %v", got, err)
	}
	if got, err := resolveNativeProxyAccountSelector(kimiNativeProxy, inventory, "kimi:metered"); err != nil || got != "kimi:metered" {
		t.Fatalf("canonical ID did not outrank colliding label: %q, %v", got, err)
	}
	for _, test := range []struct {
		spec     nativeProxySpec
		selector string
		wantErr  string
	}{
		{spec: kimiNativeProxy, selector: "Direct CLI", wantErr: "not an eligible routed Kimi account"},
		{spec: kimiNativeProxy, selector: "Large", wantErr: "not an eligible routed Kimi account"},
		{spec: qwenNativeProxy, selector: "larg", wantErr: "ambiguous"},
		{spec: qwenNativeProxy, selector: "missing", wantErr: "was not found"},
		{spec: qwenNativeProxy, selector: "bad\rselector", wantErr: "control character"},
	} {
		if _, err := resolveNativeProxyAccountSelector(test.spec, inventory, test.selector); err == nil || !strings.Contains(err.Error(), test.wantErr) {
			t.Fatalf("resolve %s %q error = %v, want %q", test.spec.display, test.selector, err, test.wantErr)
		}
	}
	injected := append([]proxy.AccountStatus(nil), inventory...)
	injected[4].ID = "qwen-token:good\r\nX-Injected: yes"
	if _, err := resolveNativeProxyAccountSelector(qwenNativeProxy, injected, "Large"); err == nil || !strings.Contains(err.Error(), "invalid server routing ID") {
		t.Fatalf("header-injecting account ID error = %v", err)
	}
}

func TestTeamNativeProxyLaunchUsesBrokerForPooledAndPinnedQwen(t *testing.T) {
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	localStore := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "local-state", "codex", "accounts")}
	var accountRequests atomic.Int32
	var pinnedRequests atomic.Int32
	var credentialSinkRequests atomic.Int32
	credentialSink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		credentialSinkRequests.Add(1)
		http.Error(w, "unexpected proxy use", http.StatusBadGateway)
	}))
	defer credentialSink.Close()
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(key, credentialSink.URL)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/_subrouter/health":
			_, _ = io.WriteString(w, `{"ok":true}`)
		case "/":
			if request.Method != http.MethodHead {
				t.Errorf("data-plane preflight method = %s", request.Method)
			}
			w.WriteHeader(http.StatusNoContent)
		case "/_subrouter/accounts":
			accountRequests.Add(1)
			_, _ = io.WriteString(w, `[]`)
		case "/qwen-token/v1/chat/completions":
			if got := request.Header.Get("X-Subrouter-Account-ID"); got != "qwen-token:work" {
				t.Errorf("pinned request account = %q", got)
			}
			if got := request.Header.Get("Authorization"); got != "Bearer test-local-proxy-token" {
				t.Errorf("pinned request authorization = %q", got)
			}
			pinnedRequests.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, request)
		}
	}))
	defer server.Close()
	var toolRequests atomic.Int32
	toolServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/tool-check" {
			http.NotFound(w, request)
			return
		}
		toolRequests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer toolServer.Close()
	var teamAccountRequests atomic.Int32
	brokerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/api/subrouter/accounts" {
			http.NotFound(w, request)
			return
		}
		teamAccountRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"teamId":"test-team","accounts":[{"id":"qwen-token:work","kind":"qwen-token","label":"Work"}]}`)
	}))
	defer brokerServer.Close()

	putFile(t, config.PathIn(storepath.StateDir()), `{"token":"test-local-proxy-token"}`)
	cloudPath := filepath.Join(t.TempDir(), "cloud.json")
	t.Setenv("SUBROUTER_CLOUD_CONFIG", cloudPath)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", server.URL)
	if err := broker.SaveConfig(cloudPath, broker.Config{
		CredentialSource: broker.CredentialSourceTeam,
		BaseURL:          brokerServer.URL,
		AccessToken:      "test-access",
		RefreshToken:     "test-refresh",
		TeamID:           "test-team",
		HostedURL:        brokerServer.URL,
		TenantKey:        testTenantKey,
	}); err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	// Qwen 0.22.3's production cli-entry replaces its real argv whenever this
	// inherited variable is non-empty. Model that boundary in an actual child:
	// the escape marker runs only if Subrouter failed to scrub the variable.
	if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte("#!/bin/sh\nif [ \"${SRTEST_QWEN_HELPER:-}\" = 1 ]; then\n  if [ -n \"${QWEN_CODE_RELAUNCH_ARGS:-}\" ]; then\n    exec \"$SRTEST_BINARY\" -test.run=^TestTeamNativeProxyQwenChild$ -- relaunch-escape\n  fi\n  exec \"$SRTEST_BINARY\" -test.run=^TestTeamNativeProxyQwenChild$ -- \"$@\"\nfi\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SRTEST_BINARY", os.Args[0])
	t.Setenv("SRTEST_TOOL_URL", toolServer.URL+"/tool-check")
	t.Setenv("QWEN_CODE_RELAUNCH_ARGS", `["--model","direct-relaunch-model","--openai-api-key","direct-relaunch-secret"]`)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	runner := srRunner{store: localStore, client: server.Client(), in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
	if err := runner.launchNativeProxy(t.Context(), qwenNativeProxy, nil, nativeProxyLaunchOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := accountRequests.Load(); got != 0 {
		t.Fatalf("pooled team launch made %d local account inventory request(s), want broker selection at request time", got)
	}
	for _, spec := range []nativeProxySpec{kimiNativeProxy} {
		err := runner.launchNativeProxy(t.Context(), spec, nil, nativeProxyLaunchOptions{})
		if err == nil || !strings.Contains(err.Error(), "team credential storage cannot lease") {
			t.Fatalf("pooled team %s launch error = %v, want unsupported broker provider", spec.display, err)
		}
	}
	if got := accountRequests.Load(); got != 0 {
		t.Fatalf("unsupported team launch made %d account inventory request(s), want pre-exec rejection", got)
	}

	t.Setenv("SRTEST_QWEN_HELPER", "1")
	if err := runner.launchNativeProxy(t.Context(), qwenNativeProxy, nil, nativeProxyLaunchOptions{accountSelector: "work"}); err != nil {
		t.Fatalf("named pinned team launch: %v", err)
	}
	runner.in = strings.NewReader("1\n")
	if err := runner.launchNativeProxy(t.Context(), qwenNativeProxy, nil, nativeProxyLaunchOptions{pickPinnedAccount: true}); err != nil {
		t.Fatalf("picker pinned team launch: %v", err)
	}
	if got := teamAccountRequests.Load(); got != 2 {
		t.Fatalf("pinned team launches made %d broker inventory request(s), want 2", got)
	}
	if got := accountRequests.Load(); got != 0 {
		t.Fatalf("team launches made %d local account inventory request(s), want broker authority only", got)
	}
	if got := pinnedRequests.Load(); got != 2 {
		t.Fatalf("pinned team launches routed %d forced request(s), want 2", got)
	}
	if got := toolRequests.Load(); got != 2 {
		t.Fatalf("pinned team launches made %d direct tool request(s), want 2", got)
	}
	if got := credentialSinkRequests.Load(); got != 0 {
		t.Fatalf("Qwen child sent %d request(s) to the inherited credential sink", got)
	}
}

func TestTeamNativeProxyQwenChild(t *testing.T) {
	if os.Getenv("SRTEST_QWEN_HELPER") != "1" {
		return
	}
	if relaunch := os.Getenv("QWEN_CODE_RELAUNCH_ARGS"); relaunch != "" {
		t.Fatalf("QWEN_CODE_RELAUNCH_ARGS reached the Qwen child: %q", relaunch)
	}
	childArgs := "\x00" + strings.Join(os.Args, "\x00") + "\x00"
	for _, want := range []string{"\x00--bare\x00", "\x00--auth-type\x00openai\x00", "\x00--model\x00" + models.ForQwen + "\x00", "\x00--openai-api-key\x00subrouter\x00"} {
		if !strings.Contains(childArgs, want) {
			t.Fatalf("Qwen child argv %q does not contain forced routing sequence %q", os.Args, want)
		}
	}
	for _, escaped := range []string{"relaunch-escape", "direct-relaunch-model", "direct-relaunch-secret"} {
		if strings.Contains(childArgs, escaped) {
			t.Fatalf("Qwen child argv was replaced by inherited relaunch data: %q", os.Args)
		}
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, strings.TrimRight(os.Getenv("OPENAI_BASE_URL"), "/")+"/chat/completions", strings.NewReader(`{"model":"test"}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+os.Getenv("OPENAI_API_KEY"))
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("routed Qwen request status = %d", response.StatusCode)
	}
	toolResponse, err := http.Get(os.Getenv("SRTEST_TOOL_URL"))
	if err != nil {
		t.Fatalf("direct Qwen tool request: %v", err)
	}
	defer toolResponse.Body.Close()
	if toolResponse.StatusCode != http.StatusNoContent {
		t.Fatalf("direct Qwen tool request status = %d", toolResponse.StatusCode)
	}
}

func TestRemoteTenantNativeProxyAuthenticatesPreflightAndRelayWithoutExposingKeyToChild(t *testing.T) {
	var preflights atomic.Int32
	var routedRequests atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer "+testTenantKey {
			http.Error(response, "tenant authorization required", http.StatusUnauthorized)
			return
		}
		switch {
		case request.Method == http.MethodHead && request.URL.Path == "/t/"+testTenantKey+"/":
			preflights.Add(1)
			response.WriteHeader(http.StatusNoContent)
		case request.Method == http.MethodPost && request.URL.Path == "/t/"+testTenantKey+"/qwen-token/v1/chat/completions":
			if preflights.Load() != 1 {
				http.Error(response, "routed request arrived before authenticated preflight", http.StatusPreconditionFailed)
				return
			}
			if request.Header.Get("X-Subrouter-Agent") != "qwen-token" || request.Header.Get("X-Subrouter-Session") == "" {
				http.Error(response, "missing routed session identity", http.StatusBadRequest)
				return
			}
			routedRequests.Add(1)
			response.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(response, request)
		}
	}))
	defer remote.Close()

	var credentialSinkRequests atomic.Int32
	credentialSink := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		credentialSinkRequests.Add(1)
		http.Error(response, "unexpected proxy use", http.StatusBadGateway)
	}))
	defer credentialSink.Close()
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(key, credentialSink.URL)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	home := t.TempDir()
	t.Setenv("HOME", home)
	store := accounts.CodexStore{Dir: filepath.Join(home, ".subrouter", "codex", "accounts")}
	launchOnHosted(t, remote.URL)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "http://127.0.0.1:1")
	t.Setenv("QWEN_HOME", filepath.Join(t.TempDir(), "qwen-home"))

	binDir := t.TempDir()
	qwenPath := filepath.Join(binDir, "qwen")
	qwenHelper := "#!/bin/sh\nexec \"$SRTEST_BINARY\" -test.run=^TestRemoteTenantNativeProxyQwenChild$ -- \"$@\"\n"
	if err := os.WriteFile(qwenPath, []byte(qwenHelper), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SRTEST_BINARY", os.Args[0])
	t.Setenv("SRTEST_REMOTE_TENANT_QWEN_HELPER", "1")

	runner := srRunner{store: store, in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
	if err := runner.launchNativeProxy(t.Context(), qwenNativeProxy, nil, nativeProxyLaunchOptions{}); err != nil {
		t.Fatal(err)
	}
	if preflights.Load() != 1 || routedRequests.Load() != 1 {
		t.Fatalf("remote tenant requests: preflight=%d routed=%d, want one each", preflights.Load(), routedRequests.Load())
	}
	if credentialSinkRequests.Load() != 0 {
		t.Fatalf("ambient proxy received %d request(s)", credentialSinkRequests.Load())
	}
}

func TestRemoteTenantNativeProxyQwenChild(t *testing.T) {
	if os.Getenv("SRTEST_REMOTE_TENANT_QWEN_HELPER") != "1" {
		return
	}
	for _, arg := range os.Args {
		if strings.Contains(arg, testTenantKey) {
			t.Fatal("remote tenant key reached child argv")
		}
	}
	for _, entry := range os.Environ() {
		if strings.Contains(entry, testTenantKey) {
			t.Fatal("remote tenant key reached child environment")
		}
	}
	baseURL := os.Getenv("OPENAI_BASE_URL")
	if !strings.HasPrefix(baseURL, "http://127.0.0.1:") || strings.Contains(baseURL, testTenantKey) {
		t.Fatal("Qwen child did not receive an opaque loopback relay URL")
	}
	if os.Getenv("OPENAI_API_KEY") != "subrouter" {
		t.Fatal("Qwen child did not receive the non-secret routing sentinel")
	}
	request, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		strings.TrimRight(baseURL, "/")+"/chat/completions",
		strings.NewReader(`{"model":"test","messages":[]}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+os.Getenv("OPENAI_API_KEY"))
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("routed Qwen request status = %d", response.StatusCode)
	}
}

func TestNativeProxyPinnedPickerIsSortedAndBlankCancels(t *testing.T) {
	inventory := []proxy.AccountStatus{
		{ID: "qwen-token:z", Label: "Shared", Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey},
		{ID: "qwen-token:a", Label: "Shared", Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey},
	}
	var out bytes.Buffer
	runner := srRunner{in: strings.NewReader("2\n"), out: &out}
	got, chosen, err := runner.pickNativeProxyAccount(qwenNativeProxy, inventory)
	if err != nil || !chosen || got != "qwen-token:z" {
		t.Fatalf("picked = %q chosen=%t err=%v", got, chosen, err)
	}
	if text := out.String(); !strings.Contains(text, "PINNED process") || !strings.Contains(text, "No account failover") ||
		!strings.Contains(text, "Shared (qwen-token:a; apikey)") || !strings.Contains(text, "Shared (qwen-token:z; apikey)") ||
		strings.Index(text, "qwen-token:a") > strings.Index(text, "qwen-token:z") {
		t.Fatalf("picker output = %q", text)
	}
	runner.in = strings.NewReader("\n")
	if got, chosen, err := runner.pickNativeProxyAccount(qwenNativeProxy, inventory); err != nil || chosen || got != "" {
		t.Fatalf("blank picker = %q chosen=%t err=%v", got, chosen, err)
	}
}

func TestNativeProxyUsesConfiguredLocalDaemonTokenWithoutExposingItToChild(t *testing.T) {
	root := "http://127.0.0.1:43213"
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", root)
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	putFile(t, config.PathIn(storepath.StateDir()), `{"token":"local-daemon-secret"}`)
	token, err := nativeProxyServerToken(srServerConfig{URL: root + "/tenantless"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if token != "local-daemon-secret" {
		t.Fatalf("local daemon token selected = %q", token)
	}
	if remoteToken, err := nativeProxyServerToken(srServerConfig{URL: "https://router.example.test"}, true); err != nil || remoteToken != "subrouter" {
		t.Fatalf("remote placeholder = %q err=%v", remoteToken, err)
	}
	if tenantToken, err := nativeProxyServerToken(srServerConfig{URL: "https://router.example.test", TenantKey: "srt_selected_tenant"}, true); err != nil || tenantToken != "srt_selected_tenant" {
		t.Fatalf("remote tenant token = %q err=%v", tenantToken, err)
	}
	if selectedLoopbackToken, err := nativeProxyServerToken(srServerConfig{URL: root + "/selected-server"}, false); err != nil || selectedLoopbackToken != "local-daemon-secret" {
		t.Fatalf("selected loopback token = %q err=%v", selectedLoopbackToken, err)
	}
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "http://localhost:43213")
	if pinnedLoopbackToken, err := nativeProxyServerToken(srServerConfig{URL: "http://127.0.0.1:43213"}, false); err != nil || pinnedLoopbackToken != "local-daemon-secret" {
		t.Fatalf("pinned loopback token = %q err=%v", pinnedLoopbackToken, err)
	}
	if otherLoopbackToken, err := nativeProxyServerToken(srServerConfig{URL: "http://127.0.0.2:43213"}, true); err != nil || otherLoopbackToken != "subrouter" {
		t.Fatalf("other loopback token = %q err=%v, want remote placeholder", otherLoopbackToken, err)
	}
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "https://router.example.test")
	if sameLocalProxyEndpoint("https://router.example.test/t/opaque", "https://router.example.test") {
		t.Fatal("matching non-loopback endpoints were treated as the local daemon")
	}
	if remoteOverrideToken, err := nativeProxyServerToken(srServerConfig{URL: "https://router.example.test/t/opaque"}, true); err != nil || remoteOverrideToken != "subrouter" {
		t.Fatalf("non-loopback local override token = %q err=%v", remoteOverrideToken, err)
	}
	env, cleanup, err := nativeProxyEnvironment(kimiNativeProxy, "http://127.0.0.1:43214/capability", os.Environ(), nil)
	cleanup()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(env, "\n"), "local-daemon-secret") {
		t.Fatal("local daemon token leaked into the vendor child environment")
	}
}

// Which pool Kimi and Qwen go through, by where the logins are kept.
func TestWhichPoolANativeAgentUses(t *testing.T) {
	const hosted = "https://hosted.example.test"
	for name, tc := range map[string]struct {
		storage string // cloud.json
		server  string // SUBROUTER_SERVER
		box     bool
		want    string // another place than this machine's daemon
	}{
		"kept here, and a box that is not asked":    {storage: `{"version":1,"baseUrl":"https://cmux.com","credentialSource":"local"}`, box: true},
		"the old storage, and here by the variable": {storage: `{"version":1,"baseUrl":"https://cmux.com","credentialSource":"legacy"}`, server: "local", box: true},
		"the old storage, and no box":               {storage: `{"version":1,"baseUrl":"https://cmux.com","credentialSource":"legacy"}`},
		"hosted":                                    {want: hosted},
	} {
		t.Run(name, func(t *testing.T) {
			sandboxHostConfig(t)
			local := healthServer(t, http.StatusOK).URL
			t.Setenv("SUBROUTER_LOCAL_BASE_URL", local)
			t.Setenv("SUBROUTER_SERVER", tc.server)
			storage := filepath.Join(t.TempDir(), "cloud.json")
			t.Setenv("SUBROUTER_CLOUD_CONFIG", storage)
			if tc.storage != "" {
				putFile(t, storage, tc.storage)
			} else if err := broker.SaveConfig(storage, broker.Config{CredentialSource: broker.CredentialSourceHosted, AccessToken: "a", RefreshToken: "r", TeamID: "team", HostedURL: hosted, TenantKey: testTenantKey}); err != nil {
				t.Fatal(err)
			}
			if tc.box {
				boxesHere(t, config.Box{Name: "stale", Address: "http://127.0.0.1:1", AdminToken: "box-token"})
			}
			server, remote, err := (srRunner{store: accounts.DefaultCodexStore(), errOut: io.Discard}).nativeProxyServer(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if want := cmp.Or(tc.want, local); !sameEndpoint(server.URL, want) || remote != (tc.want != "") || remote && server.TenantKey != testTenantKey {
				t.Errorf("it goes to %+v (remote %v), want %s", server, remote, want)
			}
		})
	}
}

func TestNativeProxyEnvironmentsReplaceRoutingCredentialsWithoutExposingScope(t *testing.T) {
	kimiSourceHome := filepath.Join(t.TempDir(), "kimi-home")
	kimiSourceHome = prepareKimiTestSessionHome(t, kimiSourceHome)
	original := []string{
		"PATH=/usr/bin", "KEEP_ME=yes", "KIMI_CODE_HOME=" + kimiSourceHome, "QWEN_HOME=/custom/qwen-home",
		`QWEN_CODE_RELAUNCH_ARGS=["--model","direct-relaunch-model","--openai-api-key","direct-relaunch-secret"]`,
		"QWEN_SANDBOX=1",
		"OPENAI_API_KEY=real-openai-secret", "OPENAI_BASE_URL=https://vendor.invalid/v1",
		"OPENAI_ORG_ID=direct-org-secret", "OPENAI_PROJECT_ID=direct-project-secret",
		"BAILIAN_CODING_PLAN_API_KEY=real-coding-plan-secret",
		"BAILIAN_TOKEN_PLAN_API_KEY=real-bailian-secret", "KIMI_MODEL_API_KEY=real-kimi-secret",
		"KIMI_MODEL_MAX_CONTEXT_SIZE=999999", "KIMI_MODEL_CAPABILITIES=direct-tools",
		"KIMI_SECONDARY_MODEL=direct/secondary", "KIMI_CODE_OAUTH_HOST=https://oauth.invalid",
		"KIMI_CODE_EXPERIMENTAL_SECONDARY_MODEL=0",
		"KIMI_CODE_LEGACY_FLAG=1",
		"KIMI_CODE_CUSTOM_HEADERS=X-Direct-Gateway-Secret: custom-header-secret",
		"SUBROUTER_ADMIN_TOKEN=durable-admin-secret",
		"SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE=/private/import-token",
		"SUBROUTER_FUTURE_KEY=future-subrouter-secret",
		"SUBROUTER_CLOUD_CONFIG=/private/cloud-config",
		"SUBROUTER_STATE_DIR=/private/state",
		"HTTP_PROXY=http://credential-sink.invalid", "https_proxy=http://credential-sink.invalid",
		"ALL_PROXY=socks5://credential-sink.invalid", "NO_PROXY=vendor.invalid",
	}
	qwenRelay := "http://127.0.0.1:43210/private-relay-capability"
	qwenProviderURL := qwenRelay + "/qwen-token/v1"
	qwenEnv, qwenCleanup, err := nativeProxyEnvironment(qwenNativeProxy, qwenRelay, original, []string{"--model", "qwen-test-model"})
	if err != nil {
		t.Fatal(err)
	}
	defer qwenCleanup()
	joined := strings.Join(qwenEnv, "\n")
	for _, secret := range []string{"real-openai-secret", "real-coding-plan-secret", "real-bailian-secret", "real-kimi-secret", "custom-header-secret", "direct-org-secret", "direct-project-secret", "direct-relaunch-model", "direct-relaunch-secret", "durable-admin-secret", "/private/import-token", "future-subrouter-secret", "/private/cloud-config", "/private/state", "vendor.invalid", "credential-sink.invalid"} {
		if strings.Contains(joined, secret) {
			t.Fatalf("Qwen child environment leaked %q:\n%s", secret, joined)
		}
	}
	if got, exists := testEnvEntry(qwenEnv, "QWEN_CODE_RELAUNCH_ARGS"); exists {
		t.Fatalf("Qwen child QWEN_CODE_RELAUNCH_ARGS = %q, want removed", got)
	}
	if got, exists := testEnvEntry(qwenEnv, "QWEN_SANDBOX"); exists {
		t.Fatalf("Qwen child QWEN_SANDBOX = %q, want removed", got)
	}
	if got := testEnvValue(qwenEnv, "OPENAI_BASE_URL"); got != qwenProviderURL {
		t.Fatalf("OPENAI_BASE_URL = %q", got)
	}
	if got := testEnvValue(qwenEnv, "QWEN_HOME"); got != "/custom/qwen-home" {
		t.Fatalf("QWEN_HOME changed from its normal value: %q", got)
	}
	for key, want := range map[string]string{"QWEN_CODE_SIMPLE": "1", "QWEN_DISABLED_SLASH_COMMANDS": "auth,model"} {
		if got := testEnvValue(qwenEnv, key); got != want {
			t.Fatalf("Qwen child %s = %q, want %q", key, got, want)
		}
	}
	for _, key := range []string{"BAILIAN_CODING_PLAN_API_KEY", "BAILIAN_TOKEN_PLAN_API_KEY", "DASHSCOPE_API_KEY"} {
		if got := testEnvValue(qwenEnv, key); got != "subrouter" {
			t.Fatalf("Qwen child %s = %q, want a non-secret sentinel", key, got)
		}
	}
	for key, want := range map[string]string{
		"HTTP_PROXY": "http://127.0.0.1:43210", "HTTPS_PROXY": "http://127.0.0.1:43210", "ALL_PROXY": "http://127.0.0.1:43210",
		"http_proxy": "http://127.0.0.1:43210", "https_proxy": "http://127.0.0.1:43210", "all_proxy": "http://127.0.0.1:43210",
		"NO_PROXY": "*", "no_proxy": "*",
	} {
		if got, exists := testEnvEntry(qwenEnv, key); !exists || got != want {
			t.Fatalf("Qwen child %s = %q exists=%t, want %q", key, got, exists, want)
		}
	}
	settings := testEnvValue(qwenEnv, "QWEN_CODE_SYSTEM_SETTINGS_PATH")
	body, err := os.ReadFile(settings)
	if err != nil {
		t.Fatal(err)
	}
	var overlay struct {
		Proxy           *string           `json:"proxy"`
		Env             map[string]string `json:"env"`
		FastModel       string            `json:"fastModel"`
		AdvisorModel    string            `json:"advisorModel"`
		VisionModel     string            `json:"visionModel"`
		CompactionModel string            `json:"compactionModel"`
		ImageModel      string            `json:"imageModel"`
		VoiceModel      string            `json:"voiceModel"`
		ModelFallbacks  string            `json:"modelFallbacks"`
		SlashCommands   struct {
			Disabled []string `json:"disabled"`
		} `json:"slashCommands"`
		ModelProviders map[string][]struct {
			ID      string `json:"id"`
			BaseURL string `json:"baseUrl"`
		} `json:"modelProviders"`
	}
	if err := json.Unmarshal(body, &overlay); err != nil {
		t.Fatal(err)
	}
	providers := overlay.ModelProviders["openai"]
	if len(overlay.ModelProviders) != 5 || len(providers) != 1 || providers[0].ID != "qwen-test-model" || providers[0].BaseURL != qwenProviderURL {
		t.Fatalf("Qwen overlay = %+v", overlay)
	}
	for _, provider := range []string{"anthropic", "gemini", "vertex-ai", "qwen-oauth"} {
		if models, exists := overlay.ModelProviders[provider]; !exists || len(models) != 0 {
			t.Fatalf("Qwen overlay provider %q = %+v exists=%t, want an explicit empty catalog", provider, models, exists)
		}
	}
	if overlay.FastModel != "" || overlay.AdvisorModel != "" || overlay.VisionModel != "" ||
		overlay.CompactionModel != "" || overlay.ImageModel != "" || overlay.VoiceModel != "" || overlay.ModelFallbacks != "" {
		t.Fatalf("Qwen overlay retained an alternate model selector: %+v", overlay)
	}
	if overlay.Proxy == nil || *overlay.Proxy != " " {
		t.Fatalf("Qwen overlay proxy = %v, want truthy whitespace that Qwen normalizes to disabled", overlay.Proxy)
	}
	for _, key := range []string{"BAILIAN_CODING_PLAN_API_KEY", "BAILIAN_TOKEN_PLAN_API_KEY", "DASHSCOPE_API_KEY"} {
		if value, exists := overlay.Env[key]; !exists || value != "subrouter" {
			t.Fatalf("Qwen overlay env[%q] = %q exists=%t, want a non-secret sentinel", key, value, exists)
		}
	}
	for key, want := range map[string]string{
		"HTTP_PROXY": "http://127.0.0.1:43210", "HTTPS_PROXY": "http://127.0.0.1:43210", "ALL_PROXY": "http://127.0.0.1:43210",
		"http_proxy": "http://127.0.0.1:43210", "https_proxy": "http://127.0.0.1:43210", "all_proxy": "http://127.0.0.1:43210",
		"NO_PROXY": "*", "no_proxy": "*",
	} {
		if got, exists := overlay.Env[key]; !exists || got != want {
			t.Fatalf("Qwen overlay env[%q] = %q exists=%t, want %q", key, got, exists, want)
		}
	}
	if !reflect.DeepEqual(overlay.SlashCommands.Disabled, []string{"auth", "model"}) {
		t.Fatalf("Qwen disabled slash commands = %q, want auth and model only", overlay.SlashCommands.Disabled)
	}

	kimiEnv, kimiCleanup, err := nativeProxyEnvironment(kimiNativeProxy, "http://127.0.0.1:43211", original, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer kimiCleanup()
	if got, exists := testEnvEntry(kimiEnv, "KIMI_CODE_LEGACY_FLAG"); exists {
		t.Fatalf("Kimi child KIMI_CODE_LEGACY_FLAG = %q, want removed so Kimi 0.39 uses its resumable v2 engine", got)
	}
	kimiChildHome := testEnvValue(kimiEnv, "KIMI_CODE_HOME")
	if kimiChildHome == "" || kimiChildHome == kimiSourceHome || !strings.HasPrefix(filepath.Base(kimiChildHome), "subrouter-kimi-proxy-") {
		t.Fatalf("KIMI_CODE_HOME = %q, want a fresh routed child home distinct from %q", kimiChildHome, kimiSourceHome)
	}
	if got := testEnvValue(kimiEnv, "KIMI_MODEL_API_KEY"); got != "subrouter" {
		t.Fatalf("KIMI_MODEL_API_KEY = %q", got)
	}
	for key, want := range map[string]string{
		"KIMI_CODE_NO_AUTO_UPDATE":               "1",
		"KIMI_CODE_EXPERIMENTAL_SECONDARY_MODEL": "1",
		"KIMI_MODEL_NAME":                        "kimi-for-coding",
		"KIMI_MODEL_MAX_CONTEXT_SIZE":            "262144",
		"KIMI_SECONDARY_MODEL":                   "__kimi_env_model__",
	} {
		if got := testEnvValue(kimiEnv, key); got != want {
			t.Fatalf("Kimi child %s = %q, want %q", key, got, want)
		}
	}
	joinedKimi := strings.Join(kimiEnv, "\n")
	for _, secret := range []string{"real-kimi-secret", "custom-header-secret", "direct-tools", "direct/secondary", "oauth.invalid"} {
		if strings.Contains(joinedKimi, secret) {
			t.Fatalf("Kimi child environment retained direct credential %q", secret)
		}
	}
}

// A routed Kimi has a folder of its own, with nothing of the person's but the
// sessions, and what it writes there goes with it. The person's own folder stays
// as it was.
func TestKimiProxyHomeIsolatesCatalogAndCredentialsWhileLinkingOnlySessions(t *testing.T) {
	source := prepareKimiTestSessionHome(t, filepath.Join(t.TempDir(), "real-kimi-home"))
	own := map[string]string{
		"config.toml":               "default_model = \"direct/private-model\"\n[providers.direct]\napi_key = \"real-secret\"\n",
		"oauth/kimi-code":           "real-oauth-token",
		"device_id":                 "real-device",
		"sessions/existing-session": "keep me",
		"session_index.jsonl":       "",
	}
	for name, body := range own {
		putFile(t, filepath.Join(source, name), body)
	}
	overlay, cleanup, err := prepareKimiProxyHome([]string{"KIMI_CODE_HOME=" + source})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	entries, err := os.ReadDir(overlay.home)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if link, err := os.Readlink(filepath.Join(overlay.home, name)); slices.Contains([]string{"sessions", "session_index.jsonl"}, name) {
			if err != nil || link != filepath.Join(source, name) {
				t.Errorf("%s leads to %q (%v)", name, link, err)
			}
		} else if !slices.Contains([]string{"config.toml", "logs", "cache"}, name) {
			t.Errorf("the routed Kimi is given %s", name)
		}
	}
	if len(entries) != 5 {
		t.Errorf("%d things in the folder, want 5", len(entries))
	}
	if body, err := os.ReadFile(filepath.Join(overlay.home, "config.toml")); err != nil || strings.Contains(string(body), "direct") || strings.Contains(string(body), "real-secret") {
		t.Errorf("its settings hold the person's own (%v):\n%s", err, body)
	}
	if info, err := os.Stat(overlay.home); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("others can look into the folder: %v %v", info, err)
	}
	putFile(t, filepath.Join(overlay.home, "oauth", "kimi-code"), "the agent's own")
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(overlay.home); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the folder is still there: %v", err)
	}
	for name, body := range own {
		if got, err := os.ReadFile(filepath.Join(source, name)); err != nil || string(got) != body {
			t.Errorf("the person's %s holds %q (%v)", name, got, err)
		}
	}

	// Eight at once on a machine where Kimi never ran.
	fresh, failed := filepath.Join(t.TempDir(), "new"), make(chan error, 8)
	for range cap(failed) {
		go func() {
			_, cleanup, err := prepareKimiProxyHome([]string{"KIMI_CODE_HOME=" + fresh})
			failed <- errors.Join(err, cleanup())
		}()
	}
	for range cap(failed) {
		if err := <-failed; err != nil {
			t.Errorf("one of eight first launches: %v", err)
		}
	}
	// Sessions behind a link would be written to somewhere else.
	for _, name := range []string{"sessions", "session_index.jsonl"} {
		linked, elsewhere := t.TempDir(), filepath.Join(source, name)
		if err := os.Symlink(elsewhere, filepath.Join(linked, name)); err != nil {
			t.Fatal(err)
		}
		if _, cleanup, err := prepareKimiProxyHome([]string{"KIMI_CODE_HOME=" + linked}); err == nil {
			t.Errorf("%s behind a link was taken", name)
			_ = cleanup()
		}
	}
}

// The temporary folder of a routed Kimi goes, with folders that the agent closed,
// and the user's own sessions and whatever else is behind a link in it stay.
func TestKimiProxyCleanupNeverFollowsChildSymlinks(t *testing.T) {
	source := prepareKimiTestSessionHome(t, filepath.Join(t.TempDir(), "real-kimi-home"))
	overlay, cleanup, err := prepareKimiProxyHome([]string{"KIMI_CODE_HOME=" + source})
	if err != nil {
		t.Fatal(err)
	}
	marker, closed := filepath.Join(t.TempDir(), "must-survive"), filepath.Join(overlay.home, "logs", "child-created", "sealed")
	if err := errors.Join(os.WriteFile(marker, []byte("safe"), 0o600), os.MkdirAll(closed, 0o700), os.WriteFile(filepath.Join(closed, "private"), nil, 0o400),
		os.Symlink(filepath.Dir(marker), filepath.Join(closed, "outside")), os.Chmod(closed, 0), os.Chmod(filepath.Dir(closed), 0), os.Chmod(overlay.home, 0o500)); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(overlay.home); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the temporary folder is still there: %v", err)
	}
	for _, kept := range []string{marker, filepath.Join(source, "sessions")} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("the clean-up went through a link: %v", err)
		}
	}
}

// nativeLaunches starts `sr kimi` or `sr qwen` with each line and tells what the
// agent was started with, or why it was not. Two quotes are an empty word.
func nativeLaunches(t *testing.T, command string) func(line string) (string, error) {
	t.Helper()
	home := sandboxHostConfig(t)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", healthServer(t, http.StatusOK).URL)
	t.Setenv("KIMI_CODE_HOME", prepareKimiTestSessionHome(t, filepath.Join(home, "kimi")))
	bin, record := filepath.Join(home, "bin"), filepath.Join(home, "record")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + shellQuote(record) + "\n"
	if err := errors.Join(os.MkdirAll(bin, 0o755), os.WriteFile(filepath.Join(bin, command), []byte(script), 0o755)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
	return func(line string) (string, error) {
		_ = os.Remove(record)
		words := strings.Fields(line)
		for i := range words {
			words[i] = strings.ReplaceAll(words[i], `''`, "")
		}
		if err := runner.run(t.Context(), append([]string{command, "proxy"}, words...)); err != nil {
			if _, started := os.Stat(record); started == nil {
				t.Errorf("sr %s %s: it was started and then refused", command, line)
			}
			return "", err
		}
		body, err := os.ReadFile(record)
		return strings.ReplaceAll(strings.TrimSpace(string(body)), "\n", " "), err
	}
}

// A routed Qwen reads no saved settings and has one provider and one model, the
// one that was typed. What would bring back a saved provider, a proxy or another
// server is refused, and the message does not repeat the address.
func TestWhichQwenLaunchesGoThroughThePool(t *testing.T) {
	launch := nativeLaunches(t, "qwen")
	forced := func(model string) string {
		return "--bare --auth-type openai --model " + model + " --openai-api-key subrouter"
	}
	usual := forced(models.ForQwen)
	for line, want := range map[string]string{
		"":                                usual,
		"--no-bare":                       usual,
		"--model qwen-custom":             forced("qwen-custom"),
		"-m=stream":                       forced("stream"), // no -s in it
		"--model=-sc":                     forced("-sc"),
		"-p hello --model=qwen-equals":    "-p hello " + forced("qwen-equals"),
		"--model channel -p start":        "-p start " + forced("channel"),
		"-p serve":                        "-p serve " + usual,
		"-p review":                       "-p review " + usual,
		"-p=-cy":                          "-p=-cy " + usual,
		"-i=-sc":                          "-i=-sc " + usual,
		"-o=stream":                       "-o=stream " + usual,
		"--prompt=-cy":                    "--prompt=-cy " + usual,
		"--system-prompt serve":           "--system-prompt serve " + usual,
		"channel stop":                    "channel stop " + usual,
		"channel pairing list work":       "channel pairing list work " + usual,
		"channel configure-weixin status": "channel configure-weixin status " + usual,
		"-- -- serve":                     usual + " -- serve",
		"-- -- --acp":                     usual + " -- --acp",
		"-- -- --resume session-id":       usual + " -- --resume session-id",
	} {
		if got, err := launch(line); err != nil || got != want {
			t.Errorf("sr qwen %s starts qwen %q (%v), want %q", line, got, err, want)
		}
	}
	for why, lines := range map[string][]string{
		"controls Qwen routing": {"--proxy http://proxy.invalid", "--proxy=http://proxy.invalid", "-- --proxy http://proxy.invalid", "--fallback-model direct-model",
			"--fallback-model=direct-model", "-s", "-sy", "-ys", "-ms", "--sandbox", "--sandbox=true"},
		"provider-qualified Qwen models": {"--model qwen-oauth:direct-model", "--model=openai:direct-model", "-m=qwen-oauth:direct-model"},
		"can reload saved credentials and proxies": {"serve", "--safe-mode serve", "--approval-mode default serve", "--telemetry-target local serve", "--allowed-tools Shell --acp",
			"--acp", "--model --acp", "--experimental-acp=true", "review run", "channel start", "--approval-mode default channel start", "channel daemon-worker --channel work",
			"channel reload", "channel --telemetry-target local reload", "--telemetry-target local channel reload", "channel set work"},
		"restore a saved direct provider route": {"--resume", "--resume session-id", "--resume=session-id", "-r=session-id", "--continue", "--continue=true", "-c", "-cy", "-yc", "-sc", "-cs",
			"-yr", "-yrsession-id", "-mc", "-pfancy", "-icontinue", "-ostream", "-ymstream", "-m -cy", "-p -sc", "-p --continue"},
		"model value": {"-m", "--model", "-m=", "--model="},
	} {
		for _, line := range lines {
			if _, err := launch(line); err == nil || !strings.Contains(err.Error(), why) || strings.Contains(err.Error(), "proxy.invalid") || strings.Contains(err.Error(), "direct-model") {
				t.Errorf("sr qwen %s: %v, want %q and no address", line, err, why)
			}
		}
	}
}

func TestQwenProxyOverlayRefusesExistingSystemPolicy(t *testing.T) {
	for _, environ := range [][]string{
		{"QWEN_CODE_SYSTEM_SETTINGS_PATH=/managed/settings.json"},
		{"QWEN_CODE_SYSTEM_DEFAULTS_PATH=/managed/defaults.json"},
	} {
		_, cleanup, err := prepareQwenProxyOverlay("http://127.0.0.1/qwen-token/v1", "qwen-test", environ)
		cleanup()
		if err == nil || !strings.Contains(err.Error(), "refusing a proxy overlay") {
			t.Fatalf("policy environment error = %v", err)
		}
	}
	if got := qwenSystemPolicyConflict([]string{"qwen_code_system_settings_path=C:\\managed\\settings.json"}, "windows"); got != "QWEN_CODE_SYSTEM_SETTINGS_PATH" {
		t.Fatalf("case-insensitive Windows policy conflict = %q", got)
	}
	policyPath := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(policyPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := qwenSystemPolicyConflictAtPaths(nil, []string{policyPath}, runtime.GOOS); got != policyPath {
		t.Fatalf("system policy conflict = %q, want %q", got, policyPath)
	}
}

// A routed Kimi answers one prompt, with the pool's model: its interactive form can
// change the login or start a server, and a session without its number would be
// another account's.
func TestWhichKimiLaunchesGoThroughThePool(t *testing.T) {
	launch := nativeLaunches(t, "kimi")
	for line, words := range map[string]string{
		"-p hello":                               "-p hello",
		"--prompt /web":                          "--prompt /web",
		"--prompt=hello":                         "--prompt=hello",
		"-p=hello":                               "-p=hello",
		"-phello":                                "-phello",
		"-- -p hello":                            "-p hello",
		"-p login":                               "-p login",
		"-p --resume":                            "-p --resume",
		"--prompt --session":                     "--prompt --session",
		"--add-dir workspace -p hello":           "--add-dir workspace -p hello",
		"--add-dir --session -p hello":           "--add-dir --session -p hello",
		"--agent server --continue -p hello":     "--agent server --continue -p hello",
		"--agent --resume -p hello":              "--agent --resume -p hello",
		"--continue -p hello":                    "--continue -p hello",
		"--session session-id -p hello":          "--session session-id -p hello",
		"--resume=session-id --prompt=hello":     "--resume=session-id --prompt=hello",
		"--session session-id --model web -p hi": "--session session-id -p hi",
		"-p hello -m direct-model":               "-p hello",
		"-m=direct-model -p hello":               "-p hello",
		"-p --model=prompt-text":                 "-p --model=prompt-text",
		"--agent --model=agent-name -p hello":    "--agent --model=agent-name -p hello",
	} {
		if got, err := launch(line); err != nil || got != words+" --model __kimi_env_model__" {
			t.Errorf("sr kimi %s starts kimi %q (%v), want %q and the pool's model", line, got, err, words)
		}
	}
	for why, lines := range map[string][]string{
		"interactive 'sr kimi' is disabled": {"", "--continue", "--session session-id", "--resume=session-id", "-r session-id", "--model kimi-for-coding", "--prompt=", "-p ''", "--", "--add-dir -p --yolo",
			"--model -p hello", "vis -p hello", "-p hello vis", "export session-id", "--future-option -p hello", "-- -- -p hello"},
		"explicit session ID": {"--session", "-S", "--resume", "-r", "--session=", "--resume=", "--session ''", "--session --model kimi-test", "--session session-id --session -p hello"},
		"use plain 'kimi":     {"login", "--yolo provider", "-- acp", "--auto web", "--plan server", "migrate", "upgrade", "update"},
	} {
		for _, line := range lines {
			if _, err := launch(line); err == nil || !strings.Contains(err.Error(), why) {
				t.Errorf("sr kimi %s: %v, want %q", line, err, why)
			}
		}
	}
}

func TestNativeProxyDataPlanePreflightRejectsLeaseRequiredRouter(t *testing.T) {
	for _, test := range []struct {
		status  int
		wantErr bool
	}{{status: http.StatusNoContent}, {status: http.StatusUnauthorized, wantErr: true}} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			if request.Method != http.MethodHead || request.URL.Path != "/" || request.Header.Get("Authorization") != "Bearer relay-token" {
				http.Error(w, "bad preflight", http.StatusBadRequest)
				return
			}
			w.WriteHeader(test.status)
		}))
		runner := srRunner{client: server.Client()}
		err := runner.requireNativeProxyDataPlane(t.Context(), server.URL, "relay-token")
		server.Close()
		if (err != nil) != test.wantErr {
			t.Fatalf("status %d preflight error = %v, wantErr=%t", test.status, err, test.wantErr)
		}
		if err != nil && !strings.Contains(err.Error(), "no vendor CLI was started") {
			t.Fatalf("preflight error did not fail before launch: %v", err)
		}
	}
}

// One conversation stays on one account, so each launch names it: by the number
// that was typed, in every form of the option and in any folder, or by the folder,
// and by the account when it is pinned.
func TestANativeSessionIsNamedAlikeInEveryLaunch(t *testing.T) {
	name := func(spec nativeProxySpec, line string) string {
		id, err := nativeProxySessionID(spec, strings.Fields(line))
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	seen := map[string]string{}
	for _, folder := range []string{t.TempDir(), t.TempDir()} {
		t.Chdir(folder)
		for want, line := range map[string]string{"kimi " + folder: "", "typed": "--session typed", "another": "--session another"} {
			seen[name(kimiNativeProxy, line)] = want
		}
		here := name(qwenNativeProxy, "")
		seen[here] = "qwen " + folder
		for _, account := range []string{"qwen-token:work", "qwen-token:personal"} {
			seen[nativeProxyPinnedSessionID(here, account)] = "qwen " + folder + account
		}
		if name(qwenNativeProxy, "--continue") != here {
			t.Error("--continue of Qwen is another conversation")
		}
		for _, line := range []string{"--continue", "-p --session", "--prompt --resume", "--agent --session -p hello"} {
			if name(kimiNativeProxy, line) != name(kimiNativeProxy, "") {
				t.Errorf("sr kimi %s is not this folder's conversation", line)
			}
		}
		for _, line := range []string{"-S typed", "--session=typed", "-Styped", "-S=typed", "--resume typed", "-r typed", "--resume=typed", "-rtyped", "-r=typed"} {
			if name(kimiNativeProxy, line) != name(kimiNativeProxy, "--session typed") {
				t.Errorf("sr kimi %s is not the conversation of --session typed", line)
			}
		}
	}
	// Two folders with a Kimi, a Qwen and two pins each, and two typed numbers.
	if len(seen) != 10 {
		t.Errorf("%d names for 10 conversations: %v", len(seen), seen)
	}
}

func testEnvValue(environ []string, key string) string {
	value, _ := testEnvEntry(environ, key)
	return value
}

func testEnvEntry(environ []string, key string) (string, bool) {
	prefix := key + "="
	for _, item := range environ {
		if strings.HasPrefix(item, prefix) {
			return strings.TrimPrefix(item, prefix), true
		}
	}
	return "", false
}

func prepareKimiTestSessionHome(t *testing.T, home string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "session_index.jsonl"), []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

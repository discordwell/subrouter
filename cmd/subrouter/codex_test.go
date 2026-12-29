package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/broker"
	"time"
)

// Which words of `sr codex` go to a model, and so through the pool, and which are
// Codex's own business and go on as they were typed.
func TestWhichCodexCommandsAreRouted(t *testing.T) {
	for line, routed := range map[string]bool{
		"":                        true,
		"exec --cd /tmp task":     true,
		"write tests":             true, // no command of Codex: the prompt
		"-- --help":               true,
		"app-server --listen off": true,
		"remote-control start":    true,
		"remote-control -c features.foo=true start":      true,
		"remote-control --config a=1 --enable bar start": true,
		"remote-control --disable bar --json start":      true,
		"--model app write":                              true, // app is the model
		"--image first.png login app":                    true, // and here a picture
		"--help":                                         false,
		"-h":                                             false,
		"--version":                                      false,
		"-V":                                             false,
		"login --help":                                   false,
		`login --config=model_provider="openai"`:         false,
		"app /tmp/project":                               false,
		`app -c openai_base_url="http://direct" /tmp`:      false,
		`-c model_provider="openai" mcp-server`:            false,
		"remote-control stop":                              false,
		"remote-control pair":                              false,
		"remote-control --help":                            false,
		"--image first.png second.png --model gpt-5 login": false,
		"--image=first.png login":                          false,
		"-i=first.png login":                               false,
		"-ifirst.png login":                                false,
	} {
		words := strings.Fields(line)
		got := codexArgs(words, "http://127.0.0.1:31415/v1", "", "")
		if slices.Contains(got, `model_provider="subrouter"`) != routed || !routed && !slices.Equal(got, words) {
			t.Errorf("sr codex %s starts codex %q, want it routed: %v", line, got, routed)
		}
	}
}

// The first connection is placed before Codex names its model, so the last one
// that is typed goes along in a header.
func TestTheModelGoesWithTheFirstConnection(t *testing.T) {
	for line, want := range map[string]string{
		"exec -m GPT-5.3-Codex-Spark task":        "GPT-5.3-Codex-Spark",
		"--model=GPT-5.3-Codex-Spark":             "GPT-5.3-Codex-Spark",
		"-m=gpt-x":                                "gpt-x",
		"-mgpt-x":                                 "gpt-x", // missed until 2026-12-29
		"-m first --model=second -- --model=text": "second",
	} {
		headers := `model_providers.subrouter.http_headers={"X-Subrouter-Agent"="codex","X-Subrouter-Model"="` + want + `"}`
		if got := codexArgs(strings.Fields(line), "http://127.0.0.1:31415/v1", "", ""); !slices.Contains(got, headers) {
			t.Errorf("sr codex %s starts codex %q, want the header of %s", line, got, want)
		}
	}
}

// A resumed command can hold the settings of an older launch. Those that name
// Subrouter's provider go, or the last of them would win; all others stay, and
// everything after `--` is text.
func TestSanitizeCodexRoutingArgs(t *testing.T) {
	for _, tc := range []struct{ args, want []string }{
		{args: []string{"resume", "-c", `model_reasoning_effort="high"`, "--config=features.foo=true", "-c"}},
		{args: []string{"exec", "--", "-c", `model_provider="openai"`, "--oss", "--local-provider", "text"}},
		{args: []string{"--oss", "--local-provider", "ollama", "--local-provider=lmstudio", "hi"}, want: []string{"hi"}},
		{args: []string{"-c", `model_providers={subrouter={env_key="STALE"}}`, "hi"}, want: []string{"hi"}},
		{args: []string{"-c", `model_providers={"subrouter"={query_params={stale="1"}}}`, "hi"}, want: []string{"hi"}},
		{args: []string{"-c", `model_providers={subrouter.base_url="http://stale.invalid"}`, "hi"}, want: []string{"hi"}},
		{args: []string{"-c", `model_providers={openai={name="mentions subrouter= only in a string"}}`}},
		{args: []string{"-c", `model_providers={openai={query_params={subrouter="not a provider"}}}`}},
	} {
		if tc.want == nil {
			tc.want = tc.args
		}
		if got := sanitizeCodexRoutingArgs(tc.args); !slices.Equal(got, tc.want) {
			t.Errorf("%q became %q, want %q", tc.args, got, tc.want)
		}
	}
	// Ours stand after the options and before the text.
	got := codexArgs([]string{"exec", "--", "-c", `model_provider="openai"`}, "http://current.example/v1", "", "")
	if ours, text := slices.Index(got, `model_provider="subrouter"`), slices.Index(got, "--"); ours < 0 || ours > text {
		t.Errorf("sr's settings are not before the text: %q", got)
	}
}

func TestDirectPlainHTTPEnvironmentStripsAmbientProxies(t *testing.T) {
	env := []string{"HTTP_PROXY=http://proxy", "https_proxy=http://proxy", "ALL_PROXY=socks5://proxy", "no_proxy=localhost", "KEEP=value"}
	got := directPlainHTTPEnvironment(env, "http://100.88.0.9:31415/v1")
	joined := strings.Join(got, "\n")
	if strings.Contains(strings.ToLower(joined), "proxy=") || !strings.Contains(joined, "KEEP=value") {
		t.Fatalf("direct plaintext environment = %v", got)
	}
	if gotHTTPS := directPlainHTTPEnvironment(env, "https://router.example/v1"); !slices.Equal(gotHTTPS, env) {
		t.Fatalf("HTTPS environment changed: %v", gotHTTPS)
	}
}

func TestCodexUtilityRunsWithoutResolvingProxyOrPublishingResumeMetadata(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, "codex-fake")
	record := filepath.Join(home, "record")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" > " + shellQuote(record) + "\nenv | grep -E '^(SUBROUTER_CODEX_LAUNCHER|SUBROUTER_CODEX_RESUME_COMMAND|SUBROUTER_CODEX_DUMMY_API_KEY|SUBROUTER_ADMIN_TOKEN|SUBROUTER_FUTURE_KEY_FILE|SUBROUTER_CLOUD_CONFIG|SUBROUTER_STATE_DIR)=' >> " + shellQuote(record) + " || true\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUBROUTER_CODEX_BIN", bin)
	t.Setenv("SUBROUTER_CODEX_SERVER", "missing-server-that-must-not-be-resolved")
	t.Setenv(subrouterCodexLauncherEnv, "stale launcher")
	t.Setenv(subrouterCodexResumeCommandEnv, "stale resume")
	t.Setenv("SUBROUTER_CODEX_DUMMY_API_KEY", "stale-key")
	t.Setenv("SUBROUTER_ADMIN_TOKEN", "durable-admin-secret")
	t.Setenv("SUBROUTER_FUTURE_KEY_FILE", "/private/future-key")
	t.Setenv("SUBROUTER_CLOUD_CONFIG", "/private/cloud-config")
	t.Setenv("SUBROUTER_STATE_DIR", "/private/state")
	for _, line := range []string{"login --help", "remote-control stop", "--help", "-V"} {
		if err := codex(strings.Fields(line)); err != nil {
			t.Fatal(err)
		}
		if body, err := os.ReadFile(record); err != nil || string(body) != line+"\n" {
			t.Fatalf("codex %s asked for a server, or got more than its words (%v)", line, err)
		}
	}
}

func TestCodexLocalLaunchKeepsDurableProxyTokenInShortLivedRelay(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/_subrouter/health" {
			http.NotFound(response, request)
			return
		}
		response.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(response, `{"status":"ok"}`)
	}))
	defer upstream.Close()
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", upstream.URL+"/v1")

	const durableToken = "durable-codex-local-token-must-not-reach-child"
	cloudPath := filepath.Join(home, "cloud.json")
	t.Setenv("SUBROUTER_CLOUD_CONFIG", cloudPath)
	if err := broker.SaveConfig(cloudPath, broker.Config{
		CredentialSource: broker.CredentialSourceLocal,
		LocalProxyToken:  durableToken,
	}); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, "codex-fake")
	record := filepath.Join(home, "record")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" > " + shellQuote(record) + "\nenv | grep '^SUBROUTER_CODEX_DUMMY_API_KEY=' >> " + shellQuote(record) + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUBROUTER_CODEX_BIN", bin)
	if err := codex([]string{"exec", "prompt"}); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	got := string(body)
	if strings.Contains(got, durableToken) || strings.Contains(got, upstream.URL) {
		t.Fatal("Codex child received durable local routing material (record redacted)")
	}
	if !strings.Contains(got, "SUBROUTER_CODEX_DUMMY_API_KEY=") ||
		!strings.Contains(got, `model_providers.subrouter.base_url="http://127.0.0.1:`) {
		t.Fatal("Codex child did not receive a loopback relay capability (record redacted)")
	}
}

// `codex remote-control start` leaves a server behind, and the pool still answers
// at the address that it was given once the command has ended (found 2026-12-29).
func TestTheServerThatRemoteControlLeavesReachesThePool(t *testing.T) {
	home := sandboxHostConfig(t)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", healthServer(t, http.StatusOK).URL+"/v1")
	bin, record := filepath.Join(home, "codex-fake"), filepath.Join(home, "record")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > "+shellQuote(record)+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUBROUTER_CODEX_BIN", bin)
	t.Setenv("SUBROUTER_CODEX_ACCOUNT_ID", "codex-work")
	if err := codex([]string{"remote-control", "start"}); err != nil {
		t.Fatal(err)
	}
	words, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	_, address, _ := strings.Cut(string(words), "model_providers.subrouter.base_url=\"")
	address, _, given := strings.Cut(address, "/v1\"")
	if !given || !strings.Contains(string(words), `"X-Subrouter-Account-ID"="codex-work"`) {
		t.Fatalf("the server was given no address, or not the account that is pinned: %s", words)
	}
	answer, err := http.Get(address + "/_subrouter/health")
	if err != nil {
		t.Fatal(err)
	}
	defer answer.Body.Close()
	if answer.StatusCode != http.StatusOK {
		t.Fatalf("%s says %s", address, answer.Status)
	}
}

// How long its turns wait for room is the launch's to say, by upstream's options: they go to the daemon in a header and not to Codex,
// and what stands behind -- is the prompt.
func TestCodexSaysHowLongItsTurnsWait(t *testing.T) {
	home := sandboxHostConfig(t)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", healthServer(t, http.StatusOK).URL+"/v1")
	bin, record := filepath.Join(home, "codex-fake"), filepath.Join(home, "record")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > "+shellQuote(record)+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUBROUTER_CODEX_BIN", bin)
	for line, want := range map[string]string{
		"exec --retry-interval 2s --retry-max-wait=10m hi": `X-Subrouter-Retry="interval=2s,max-wait=10m0s"`,
		"--persist-capacity exec hi":                       `X-Subrouter-Capacity-Retry="persist"`,
		"exec -- --retry-interval 2s --persist-capacity":   "",
		"exec --retry-max-wait 2h hi":                      "refused",
	} {
		_ = os.Remove(record)
		err := codex(strings.Fields(line))
		started, _ := os.ReadFile(record)
		sent, prompt := strings.Contains(string(started), "-Retry"), strings.Contains(string(started), "--\n--retry-interval\n2s\n--persist-capacity\n")
		if (err != nil || len(started) == 0) != (want == "refused") || want != "refused" && (!strings.Contains(string(started), want) || sent != (want != "") || prompt != (want == "") || !prompt && strings.Contains(string(started), "\n--")) {
			t.Errorf("sr codex %s ends with %v and starts codex with\n%s", line, err, started)
		}
	}
}

func TestCodexArgsDropsStaleSubrouterOverridesFromResume(t *testing.T) {
	parentOverride := `model_providers={subrouter={name="Parent",base_url="http://parent-table.example/v1",env_key="STALE",query_params={stale="1"},wire_api="responses"}}`
	got := codexArgs([]string{
		"resume",
		"-c", parentOverride,
		"-c", `model_provider="subrouter"`,
		"-c", `model_providers.subrouter={name="Retired",base_url="http://whole-table-retired.invalid/v1",wire_api="responses"}`,
		"--config", `model_providers.subrouter.base_url="http://retired.invalid/v1"`,
		`--config=model_providers.subrouter.supports_websockets=false`,
		`-c=chatgpt_base_url="http://retired.invalid/backend-api"`,
		`-cmodel_providers.subrouter.base_url="http://attached-retired.invalid/v1"`,
		"-c", `model="gpt-5.6-sol"`,
		"thread-id",
	}, "http://current.example/v1", "", "")
	joined := strings.Join(got, "\n")
	if strings.Contains(joined, "retired.invalid") || strings.Contains(joined, "supports_websockets=false") {
		t.Fatalf("stale routing override survived:\n%s", joined)
	}
	if strings.Contains(joined, parentOverride) || strings.Contains(joined, `env_key="STALE"`) || strings.Contains(joined, `query_params={stale="1"}`) {
		t.Fatalf("stale parent-table provider override survived:\n%s", joined)
	}
	for _, want := range []string{
		`model_provider="subrouter"`,
		`model_providers.subrouter.base_url="http://current.example/v1"`,
		`model_providers.subrouter.supports_websockets=true`,
		`model="gpt-5.6-sol"`,
		"thread-id",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in:\n%s", want, joined)
		}
	}
	if strings.Count(joined, `model_provider="subrouter"`) != 1 {
		t.Fatalf("model provider was not canonicalized:\n%s", joined)
	}
	lastAssignment := ""
	for i := 0; i+1 < len(got); i++ {
		if got[i] == "-c" || got[i] == "--config" {
			lastAssignment = got[i+1]
			i++
		}
	}
	if !strings.HasPrefix(lastAssignment, `model_providers.subrouter={`) || strings.Contains(lastAssignment, "Parent") {
		t.Fatalf("last config is not the authoritative whole provider table: %q", lastAssignment)
	}
}

func TestCodexChildEnvMarksSubrouterResumeCommand(t *testing.T) {
	got := codexChildEnv([]string{
		"A=1",
		"SUBROUTER_ADMIN_TOKEN=admin-secret",
		"SUBROUTER_FUTURE_SECRET_FILE=/private/future",
		"SUBROUTER_CLOUD_CONFIG=/private/cloud-config",
		"SUBROUTER_STATE_DIR=/private/state",
		subrouterCodexLauncherEnv + "=old",
		subrouterCodexResumeCommandEnv + "=old resume",
	}, "local-secret", "subrouter")
	joined := strings.Join(got, "\n")
	for i, want := range []string{
		subrouterCodexLauncherEnv + "=subrouter codex",
		subrouterCodexResumeCommandEnv + "=subrouter codex resume",
		"SUBROUTER_CODEX_DUMMY_API_KEY=local-secret",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("required child environment entry %d is missing", i)
		}
	}
	for i, forbidden := range []string{"admin-secret", "/private/future", "/private/cloud-config", "/private/state"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("durable Subrouter secret entry %d was retained", i)
		}
	}
}

func TestRunCodexCommandReportsChildSignalWithoutSendingIt(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "codex-signal")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nkill -TERM $$\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	err := runCodexCommand(bin, nil, os.Environ())
	if err == nil || !strings.Contains(err.Error(), "signal: terminated") {
		t.Fatalf("runCodexCommand error = %v, want the child's signal", err)
	}
}

// Codex voice makes a setup POST to <call base>/live and a sideband WebSocket
// to <ws base>/live/<call-id>. Without the ws base override Codex dials
// api.openai.com directly, bypassing sr, so both keys must point at sr.
func TestCodexArgsRoutesRealtimeVoiceThroughSubrouter(t *testing.T) {
	for _, tc := range []struct {
		name    string
		baseURL string
		root    string
	}{
		{name: "local", baseURL: "http://127.0.0.1:31415/v1", root: "http://127.0.0.1:31415"},
		{name: "tenant", baseURL: "https://sr.example/t/sk-team/v1", root: "https://sr.example/t/sk-team"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := codexArgs([]string{
				"-c", `experimental_realtime_ws_base_url="wss://stale.invalid/v1"`,
				"--config", `experimental_realtime_webrtc_call_base_url="https://stale.invalid/v1"`,
				"prompt",
			}, tc.baseURL, "", "")
			joined := strings.Join(got, "\n")
			if strings.Contains(joined, "stale.invalid") {
				t.Fatalf("user realtime override survived:\n%s", joined)
			}
			for _, want := range []string{
				`experimental_realtime_ws_base_url="` + tc.root + `/v1/live"`,
				`experimental_realtime_webrtc_call_base_url="` + tc.root + `/v1"`,
			} {
				if !slices.Contains(got, want) {
					t.Fatalf("missing %q in:\n%s", want, joined)
				}
			}
		})
	}
}

// The human's ~/.codex login never reaches a router (PATCHES §22; upstream
// #616 sends a fresh one from a pinned launch to a tailnet router).
func TestCodexArgsPinnedLaunchSendsNoChatGPTLogin(t *testing.T) {
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	login := `{"tokens":{"id_token":"x.e30.y","access_token":"access","refresh_token":"refresh","account_id":"acct"},"last_refresh":"` + time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano) + `"}`
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(login), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, baseURL := range []string{"http://router:31415/v1", "http://127.0.0.1:31415/v1", "http://100.64.0.7:31415/v1"} {
		pinned := strings.Join(codexArgs([]string{"exec", "prompt"}, baseURL, "", "lawrence@manaflow.ai"), "\n")
		if strings.Contains(pinned, "requires_openai_auth") || !strings.Contains(pinned, `experimental_bearer_token="subrouter"`) {
			t.Fatalf("%s: a pinned launch must keep the bearer provider:\n%s", baseURL, pinned)
		}
	}
}

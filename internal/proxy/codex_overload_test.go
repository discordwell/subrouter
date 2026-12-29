package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// codexOverloadPool is a fake pool where a named set of OAuth tokens is
// "overloaded": those accounts open every stream with server_is_overloaded,
// every other account completes. It records the token order it saw.
func codexOverloadPool(t *testing.T, overloaded ...string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	bad := map[string]bool{}
	for _, token := range overloaded {
		bad[token] = true
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		seen = append(seen, token)
		mu.Unlock()
		if bad[token] {
			codexEgressWriteOverloaded(w)
			return
		}
		codexEgressWriteCompleted(w, token)
	}))
	t.Cleanup(server.Close)
	return server, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

func codexOverloadServer(t *testing.T, poolURL *url.URL, accountCount int, enabled bool) Server {
	t.Helper()
	server := codexEgressServer(t, poolURL, nil, accountCount)
	if enabled {
		server.CodexOverloadFailover = &CodexOverloadFailoverConfig{Enabled: true}
	}
	return server
}

// The first account answers server_is_overloaded; the same request completes
// on the second account, the session sticks to it, and the overloaded account
// is out of routing for this pool.
func TestCodexOverloadFailoverSwitchesAccountAndSticks(t *testing.T) {
	pool, seen := codexOverloadPool(t, "oauth-token-0")
	poolURL, _ := url.Parse(pool.URL)
	server := codexOverloadServer(t, poolURL, 2, true)
	fastCapacityGaps(server.CodexOverloadFailover, 5*time.Millisecond)
	// Arrive as a sticky session already on account 0, the way a live
	// conversation would.
	if _, err := server.Sessions.Put("codex", "session-a", "codex-account-0", ""); err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(server.Handler())
	defer proxy.Close()

	status, body := codexEgressPost(t, proxy.URL, "session-a")
	if status != http.StatusOK || !strings.Contains(body, "served-from-oauth-token-1") {
		t.Fatalf("status=%d body=%s, want completion from account 1", status, body)
	}
	if strings.Contains(body, "server_is_overloaded") {
		t.Fatalf("overloaded stream leaked to the client: %s", body)
	}
	// Load shedding usually clears on a quick retry, so the session's own
	// account gets one more try before the request moves (upstream's
	// expectation, restored with the quick retry; PATCHES section 27).
	if got := seen(); len(got) != 3 || got[0] != "oauth-token-0" || got[1] != "oauth-token-0" || got[2] != "oauth-token-1" {
		t.Fatalf("pool saw %v, want account 0 twice then account 1", got)
	}

	// Second turn of the same session: straight to the account that served it.
	status, body = codexEgressPost(t, proxy.URL, "session-a")
	if status != http.StatusOK || !strings.Contains(body, "served-from-oauth-token-1") {
		t.Fatalf("second turn status=%d body=%s", status, body)
	}
	if got := seen(); len(got) != 4 || got[3] != "oauth-token-1" {
		t.Fatalf("pool saw %v, want the second turn to go only to account 1", got)
	}

	// A brand-new session must also avoid the overloaded account while the
	// mark is fresh.
	status, body = codexEgressPost(t, proxy.URL, "session-b")
	if status != http.StatusOK || !strings.Contains(body, "served-from-oauth-token-1") {
		t.Fatalf("new session status=%d body=%s", status, body)
	}
	if got := seen(); got[len(got)-1] != "oauth-token-1" {
		t.Fatalf("new session was routed to the overloaded account: %v", got)
	}
}

// Upstream's TestCodexCapacitySessionBanSkipsRepeatedAccountAtProxyBoundary
// (#599) is not here: it pins upstream's per-session account ban, which this
// fork does not carry (PATCHES §27: capacity eviction is the warm rule's one
// new exit). The fork's eviction claims are in codex_capacity_marks_test.go.

// Accounts first, then egress: when every account fails, the regional egress
// still gets its turn and serves the request.
func TestCodexOverloadFailoverFallsThroughToEgress(t *testing.T) {
	pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if region := r.Header.Get(codexEgressHeader); region != "" {
			codexEgressWriteCompleted(w, region)
			return
		}
		codexEgressWriteOverloaded(w)
	}))
	defer pool.Close()
	poolURL, _ := url.Parse(pool.URL)
	var calls atomic.Int32
	fra := codexEgressTestProxy(t, "fra", &calls)
	server := codexEgressServer(t, poolURL, []*url.URL{fra}, 2)
	server.CodexOverloadFailover = &CodexOverloadFailoverConfig{Enabled: true}
	fastCapacityGaps(server.CodexOverloadFailover, 5*time.Millisecond)
	proxy := httptest.NewServer(server.Handler())
	defer proxy.Close()

	status, body := codexEgressPost(t, proxy.URL, "session-d")
	if status != http.StatusOK || !strings.Contains(body, "served-from-fra") {
		t.Fatalf("status=%d body=%s, want the egress to serve after both accounts failed", status, body)
	}
	if calls.Load() != 1 {
		t.Fatalf("egress calls=%d, want 1", calls.Load())
	}
}

// --- upstream #373 (e2cdd06, as at c9303d3): capacity-failure detection ---
// Ported verbatim (PATCHES section 27, the 389/373 port).

// Codex has answered "Selected model is at capacity" as a 400 or 429 JSON
// body, as an SSE error on a non-2xx status, and as a 2xx JSON error body. All
// of them are capacity failures; client errors and quota codes never are, even
// when their message happens to mention capacity.
// No other test sees one of the rarer codes or words for it go: the client then gets the refusal, and nothing tries again.
func TestCodexCapacityClassifierRecognizesBodiesOnAnyStatus(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		contentType string
		body        string
		want        bool
	}{
		{"400 json server_is_overloaded", 400, "application/json", `{"error":{"code":"server_is_overloaded","message":"busy"}}`, true},
		{"429 json server_overloaded type", 429, "application/json", `{"error":{"type":"server_overloaded","message":"busy"}}`, true},
		{"400 json at-capacity message", 400, "application/json", `{"error":{"message":"Selected model is at capacity. Please try a different model.","code":null}}`, true},
		{"400 json temporarily overloaded", 400, "application/json; charset=utf-8", `{"error":{"message":"The engine is temporarily overloaded"}}`, true},
		// Upstream #479: a gateway that flattens the error into plain text.
		{"400 plain at-capacity message", 400, "text/plain", `Selected model is at capacity. Please try a different model.`, true},
		{"429 json slow_down", 429, "application/json", `{"error":{"code":"slow_down"}}`, true},
		{"2xx json error body", 200, "application/json", `{"error":{"code":"server_is_overloaded","message":"busy"}}`, true},
		{"2xx json failed response object", 200, "application/json", `{"object":"response","status":"failed","error":{"code":"slow_down","message":"x"}}`, true},
		{"400 sse error event", 400, "text/event-stream", "data: {\"type\":\"error\",\"code\":\"server_is_overloaded\",\"message\":\"busy\"}\n\n", true},
		{"503 status", 503, "application/json", `{}`, true},
		{"400 context length", 400, "application/json", `{"error":{"code":"context_length_exceeded","message":"model is at capacity"}}`, false},
		{"400 invalid_* code with capacity words", 400, "application/json", `{"error":{"code":"invalid_value","message":"temporarily overloaded"}}`, false},
		{"400 invalid_request_error type", 400, "application/json", `{"error":{"type":"invalid_request_error","message":"model is at capacity"}}`, false},
		{"429 usage limit", 429, "application/json", `{"error":{"type":"usage_limit_reached","message":"quota"}}`, false},
		{"429 rate limit code", 429, "application/json", `{"error":{"code":"rate_limit_exceeded"}}`, false},
		{"429 insufficient quota", 429, "application/json", `{"error":{"code":"insufficient_quota"}}`, false},
		{"400 unknown code", 400, "application/json", `{"error":{"code":"something_new"}}`, false},
		{"2xx json success", 200, "application/json", `{"object":"response","status":"completed","error":null,"output":[{"type":"message","content":[{"type":"output_text","text":"model is at capacity"}]}]}`, false},
		{"404 plain", 404, "text/plain", `not found`, false},
	}
	for _, test := range cases {
		response := &http.Response{
			StatusCode: test.status,
			Header:     http.Header{"Content-Type": []string{test.contentType}},
			Body:       io.NopCloser(strings.NewReader(test.body)),
		}
		failed, _, replaced := codexOverloadFailure(response)
		if failed != test.want {
			t.Errorf("%s: capacity = %v, want %v", test.name, failed, test.want)
		}
		rest, err := io.ReadAll(replaced.Body)
		if err != nil || string(rest) != test.body {
			t.Errorf("%s: body after classification = %q (err %v), want the original", test.name, rest, err)
		}
	}
}

// Codex shows nothing for a reasoning item until its first delta, so a
// capacity failure that lands after an output_item.added (or any other
// non-visible event) is still a pre-output failure the peek must catch. Once a
// delta or finished item has been seen, the failure belongs to the client.
func TestCodexStreamPeekContinuesUntilFirstVisibleOutput(t *testing.T) {
	failed := "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_is_overloaded\"}}}\n\n"
	cases := []struct {
		name string
		body string
		want codexFailureClass
	}{
		{"after reasoning item", "data: {\"type\":\"response.created\"}\n\n" +
			"data: {\"type\":\"response.in_progress\"}\n\n" +
			"data: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"reasoning\"}}\n\n" +
			"data: {\"type\":\"response.reasoning_summary_part.added\"}\n\n" + failed, codexFailureServer},
		{"after preamble message item and rate limit event", "event: response.created\ndata: {\"type\":\"response.created\"}\n\n" +
			"data: {\"type\":\"codex.rate_limits\"}\n\n" +
			": keepalive\n\n" +
			"data: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"message\"}}\n\n" +
			"data: {\"type\":\"response.content_part.added\"}\n\n" + failed, codexFailureServer},
		{"after a text delta", "data: {\"type\":\"response.created\"}\n\n" +
			"data: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"message\"}}\n\n" +
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n" + failed, codexFailureNone},
		{"after a reasoning summary delta", "data: {\"type\":\"response.created\"}\n\n" +
			"data: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"thinking\"}\n\n" + failed, codexFailureNone},
		{"after a finished item", "data: {\"type\":\"response.created\"}\n\n" +
			"data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"reasoning\"}}\n\n" + failed, codexFailureNone},
	}
	for _, test := range cases {
		response := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(test.body)),
		}
		class, replaced := azureCodexStreamFailure(response)
		if class != test.want {
			t.Errorf("%s: class = %v, want %v", test.name, class, test.want)
		}
		rest, err := io.ReadAll(replaced.Body)
		if err != nil || string(rest) != test.body {
			t.Errorf("%s: restitched body = %q (err %v), want the original", test.name, rest, err)
		}
	}
}

// An upstream that goes quiet before any output (a long think with no
// summary) must not hold the stream hostage: the peek gives up after its time
// cap and hands back every byte, including ones that arrive later.
func TestCodexStreamPeekIsTimeBounded(t *testing.T) {
	const head = "data: {\"type\":\"response.created\"}\n\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"reasoning\"}}\n\n"
	const tail = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"late\"}\n\n"
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		go func() {
			_, _ = io.WriteString(writer, head)
			time.Sleep(time.Minute)
			_, _ = io.WriteString(writer, tail)
			_ = writer.Close()
		}()
		started := time.Now()
		class, response := azureCodexStreamFailure(&http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader})
		if held := time.Since(started); class != codexFailureNone || held == 0 || held >= time.Minute {
			t.Fatalf("a stream that is quiet for a minute counts as %v and is held for %v, want no failure and a part of the minute", class, held)
		}
		if rest, err := io.ReadAll(response.Body); err != nil || string(rest) != head+tail {
			t.Fatalf("the client gets %q (err %v), want %q", rest, err, head+tail)
		}
	})
}

// Each layer that chooses looks at how an answer opens, and what lies between them wraps its body. A quiet answer is held
// once for all of them, or each would keep it from the client for seconds more.
func TestAQuietCodexAnswerIsHeldOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		quiet := roundTripFunc(func(*http.Request) (*http.Response, error) {
			reader, writer := io.Pipe()
			go func() {
				_, _ = io.WriteString(writer, "data: {\"type\":\"response.created\"}\n\n")
				time.Sleep(time.Minute)
				_ = writer.Close()
			}()
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader}, nil
		})
		server := &Server{SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), Sessions: newSessionStore(t), CodexOverloadFailover: withoutCapacityRetry()}
		request, _ := http.NewRequest(http.MethodPost, "http://openai.example/responses", strings.NewReader("{}"))
		request = request.WithContext(context.WithValue(request.Context(), requestProgressKey{}, &requestProgress{}))
		transport := upstreamLayers{usageLimit: &usageLimitRetryTransport{commitFirstSuccess: true}, codexOverload: &codexOverloadFailoverTransport{}, azureCodex: &azureCodexFallbackTransport{}}.build(
			codexLimitTransport{base: quiet}, &upstreamAttempt{server: server, provider: accounts.ProviderCodex, agent: "codex", session: "s", account: accounts.Account{ID: "a", Provider: accounts.ProviderCodex}, getBody: request.GetBody})
		began := time.Now()
		response, err := transport.RoundTrip(request)
		if held := time.Since(began); err != nil || held != codexStreamPeekTimeout {
			t.Fatalf("%v, held for %v, want %v", err, held, codexStreamPeekTimeout)
		}
		_, _ = io.Copy(io.Discard, response.Body)
	})
}

// --- upstream #371 (a794582), the prerequisite of #389's same-account replay ---

// The capacity layer moves a turn from account 0, which is overloaded, to
// another, and that one answers 401. The layer below it has to count the 401
// against the account that gave it and not against the overloaded one, and the
// turn and its session land on the third.
func TestCodexOverloadSwitchChargesUsageFailureToSelectedAccount(t *testing.T) {
	var rejected atomic.Value
	poolURL, seen := codexPinPool(t, func(w http.ResponseWriter, token string, _ int) bool {
		if token == "oauth-token-0" {
			codexEgressWriteOverloaded(w)
			return true
		}
		if rejected.CompareAndSwap(nil, token); rejected.Load() != token {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"code":"token_expired","message":"expired"}}`)
		return true
	})
	server := codexOverloadServer(t, poolURL, 3, true)
	server.SchedulerRef = selectacct.NewSchedulerRef(server.Scheduler)
	fastCapacityGaps(server.CodexOverloadFailover, time.Millisecond)
	if _, err := server.Sessions.Put("codex", "session-g", "codex-account-0", ""); err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(server.Handler())
	defer proxy.Close()

	status, body := codexEgressPost(t, proxy.URL, "session-g")
	second, third := "1", "2"
	if rejected.Load() == "oauth-token-2" {
		second, third = third, second
	}
	if status != http.StatusOK || !strings.Contains(body, "served-from-oauth-token-"+third) {
		t.Fatalf("status=%d body=%s after %v, want account %s to serve the turn", status, body, seen(), third)
	}
	for id, want := range map[string]bool{"codex-account-0": false, "codex-account-" + second: true} {
		if _, marked := server.SchedulerRef.ExhaustedUntilFor(accounts.ProviderCodex, id, ""); marked != want {
			t.Errorf("the 401 of account %s counts against %s: %v, want %v", second, id, marked, want)
		}
	}
	if pinned := codexPinnedTo(t, server, "session-g"); pinned != "codex-account-"+third {
		t.Errorf("the session is on %s, want account %s", pinned, third)
	}
}

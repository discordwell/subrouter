package proxy

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/transcript"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/gorilla/websocket"
	"github.com/klauspost/compress/zstd"
)

func azureCodexTestServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *url.URL) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server, mustURL(t, server.URL+"/openai/v1")
}

func azureCodexFallbackServer(t *testing.T, azureURL *url.URL, poolURL *url.URL, accountCount int) Server {
	t.Helper()
	pool := make([]accounts.Account, 0, accountCount)
	for index := range accountCount {
		pool = append(pool, accounts.Account{
			ID:       fmt.Sprintf("codex-account-%d", index),
			AuthMode: accounts.AuthModeOAuth,
			Token:    fmt.Sprintf("oauth-token-%d", index),
		})
	}
	return Server{
		CodexUpstream: poolURL,
		Accounts:      pool,
		Sessions:      newSessionStore(t),
		Scheduler:     selectacct.NewScheduler(nil),
		MaxBodyBytes:  1 << 20,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		// The Azure diversion is under test, not the capacity retry before it
		// (upstream #389).
		CodexOverloadFailover: withoutCapacityRetry(),
		AzureCodex: &AzureCodexConfig{
			Endpoints: []AzureCodexEndpoint{{
				Name:        "test-azure",
				BaseURL:     azureURL,
				APIKey:      "azure-key",
				Deployments: map[string]string{"gpt-5.6-codex": "codex-deployment"},
			}},
		},
	}
}

// An azureStage is a daemon in front of a made-up ChatGPT and a made-up Azure, and what each of them was asked.
type azureStage struct {
	url   string
	mu    sync.Mutex
	calls []azureCall
}

type azureCall struct {
	key, path, body string // key is the token of an account of the pool, or that of an endpoint
	header          http.Header
}

// says answers a call. nth counts what the same provider was asked before.
type says func(w http.ResponseWriter, call azureCall, nth int)

func saying(status int, contentType, body string) says {
	return func(w http.ResponseWriter, _ azureCall, _ int) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// opens is a 200 whose stream begins with these events.
func opens(events ...string) says {
	return saying(http.StatusOK, "text/event-stream", "data: "+strings.Join(events, "\n\ndata: ")+"\n\n")
}

func once(one, then says) says {
	return func(w http.ResponseWriter, call azureCall, nth int) {
		if nth == 0 {
			one(w, call, nth)
			return
		}
		then(w, call, nth)
	}
}

func breaksOff(http.ResponseWriter, azureCall, int) { panic(http.ErrAbortHandler) }

var (
	fromAzure = saying(http.StatusOK, "application/json", `{"id":"from Azure"}`)
	fromPool  = saying(http.StatusOK, "application/json", `{"id":"from the pool"}`)
	poolSpent = saying(http.StatusTooManyRequests, "application/json", `{"error":{"type":"usage_limit_reached","message":"quota"}}`)
)

func newAzureStage(t *testing.T, poolAccounts int, pool, azure says, change func(*Server)) *azureStage {
	t.Helper()
	stage := &azureStage{}
	plays := func(who says) *httptest.Server {
		asked := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			call := azureCall{strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), r.URL.Path, string(body), r.Header}
			stage.mu.Lock()
			nth := asked
			asked++
			stage.calls = append(stage.calls, call)
			stage.mu.Unlock()
			who(w, call, nth)
		}))
		t.Cleanup(server.Close)
		return server
	}
	server := azureCodexFallbackServer(t, mustURL(t, plays(azure).URL+"/openai/v1"), mustURL(t, plays(pool).URL), poolAccounts)
	server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)) // a refusal is remembered
	if change != nil {
		change(&server)
	}
	daemon := httptest.NewServer(server.Handler())
	t.Cleanup(daemon.Close)
	stage.url = daemon.URL
	return stage
}

// turn sends a turn, or a GET when it has no body, and gives its answer and whom the daemon asked for it.
func (s *azureStage) turn(t *testing.T, path, body string, headers ...string) (int, string, http.Header, []azureCall) {
	t.Helper()
	s.mu.Lock()
	before := len(s.calls)
	s.mu.Unlock()
	method := http.MethodPost
	if body == "" {
		method = http.MethodGet
	}
	request, err := http.NewRequest(method, s.url+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	for i := 0; i < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	got, err := io.ReadAll(response.Body)
	if err != nil {
		t.Errorf("the answer broke off: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return response.StatusCode, string(got), response.Header, slices.Clone(s.calls[before:])
}

// keys names whom the calls went to, in order.
func keys(calls []azureCall) (all []string) {
	for _, call := range calls {
		all = append(all, call.key)
	}
	return all
}

const azureTurn = `{"model":"gpt-5.6-codex","session_id":"s","conversation_id":"c","thread_id":"t","store":false,"input":[]}`

// A chat that no account can serve goes on at Azure and stays there, where its cache is now: over a restart too, which
// once sent it back to OpenAI with reasoning that OpenAI cannot read. When it leaves again is in the story
// azure-goes-on-when-no-codex-account-can.
func TestAChatOfASpentPoolGoesOnAtAzure(t *testing.T) {
	t.Parallel()
	pins := filepath.Join(t.TempDir(), "pins.json")
	keepsPins := func(s *Server) {
		s.AzureCodex.PinStorePath = pins
		s.AzureCodex.Endpoints[0].Deployments[AzureCodexDefaultDeploymentKey] = "for all others"
	}
	stage := newAzureStage(t, 2, poolSpent, fromAzure, keepsPins)
	status, got, header, calls := stage.turn(t, "/responses", azureTurn)
	if status != http.StatusOK || !strings.Contains(got, "from Azure") || len(calls) != 3 {
		t.Fatalf("%d %s after asking %v, want both accounts asked, and then Azure's answer", status, got, keys(calls))
	}
	if account := header.Get(subrouterAccountHeader); account != "" {
		t.Errorf("Azure's answer is put down to the account %s", account)
	}
	paid := calls[2]
	var sent map[string]any
	if err := json.Unmarshal([]byte(paid.body), &sent); err != nil || paid.key != "azure-key" || paid.header.Get("Api-Key") != "azure-key" || paid.path != "/openai/v1/responses" {
		t.Fatalf("Azure got %+v (%v)", paid, err)
	}
	// Azure refuses the names of ChatGPT's own fields, and caches by the key.
	if cache, _ := sent["prompt_cache_key"].(string); cache == "" || len(sent) != 4 || sent["model"] != "codex-deployment" || sent["store"] != false || sent["input"] == nil {
		t.Errorf("Azure got %s", paid.body)
	}
	stays := func(when string, stage *azureStage, asked int) {
		t.Helper()
		if _, _, _, calls := stage.turn(t, "/responses", azureTurn); len(calls) != asked || calls[asked-1].key != "azure-key" || calls[asked-1].body != paid.body {
			t.Errorf("%s: asked %v, want %d, Azure the last, and with the same cache key", when, keys(calls), asked)
		}
	}
	stage.turn(t, "/responses", strings.Replace(azureTurn, `"s"`, `"another"`, 1)) // which goes there beside it
	stays("the next turn, while everybody knows that no plan has room", stage, 1)
	stays("after a restart, which has forgotten that", newAzureStage(t, 2, poolSpent, fromAzure, keepsPins), 3)
	if _, got, _, _ := newAzureStage(t, 2, fromPool, fromAzure, keepsPins).turn(t, "/responses", azureTurn); strings.Contains(got, "from Azure") {
		t.Error("Azure is paid while a plan has room")
	}
}

// Each Azure resource has a cache of its own. So a chat stays with the one that answered it, also when its first one, which
// had failed then, answers again.
func TestAChatStaysAtTheAzureThatHasItsCache(t *testing.T) {
	for n := range 6 { // the chats begin at either one
		stage := newAzureStage(t, 1, poolSpent, once(saying(http.StatusInternalServerError, "text/plain", ""), fromAzure), func(s *Server) {
			other := s.AzureCodex.Endpoints[0]
			other.Name, other.APIKey = "other-azure", "other-azure-key"
			s.AzureCodex.Endpoints = append(s.AzureCodex.Endpoints, other)
		})
		turn := strings.Replace(azureTurn, `"s"`, fmt.Sprintf(`"%d"`, n), 1)
		_, _, _, first := stage.turn(t, "/responses", turn)
		_, _, _, next := stage.turn(t, "/responses", turn)
		if len(first) != 3 || len(next) != 1 || next[0].key != first[2].key {
			t.Errorf("chat %d: asked %v, and then %v, want the one that answered", n, keys(first), keys(next))
		}
	}
}

// Azure costs money. It is asked where the pool failed and Azure may not. In every other case the client gets the pool's
// own answer, to the last byte.
func TestWhoAnswersWhenThePoolFails(t *testing.T) {
	const created = `{"type":"response.created"}`
	failed := func(code string) string {
		return `{"type":"response.failed","response":{"error":{"code":"` + code + `"}}}`
	}
	model := func(name string) string { return strings.Replace(azureTurn, "gpt-5.6-codex", name, 1) }
	some := func(s *Server) { s.AzureCodex.Models = []string{"gpt-5.6*", "gpt-5.3-codex"} }
	for _, row := range []struct {
		name     string
		accounts int
		pool     says
		azure    says // answers, unless it is said here
		path     string
		body     string
		headers  []string
		change   func(*Server)
		asked    int // times that the pool is asked
		paid     bool
	}{
		// The tries of all layers together are counted, or each layer would walk through the whole pool.
		{name: "twelve accounts are spent", accounts: 12, pool: poolSpent, asked: azureCodexPoolRetryBudget + 1, paid: true},
		{name: "it has no account", pool: fromPool, paid: true},
		{name: "it fails with a 500", accounts: 1, pool: saying(http.StatusInternalServerError, "application/json", `{}`), asked: 1, paid: true},
		{name: "the model has no room, and the stream ends with that", accounts: 1, pool: saying(http.StatusOK, "text/event-stream", "data: "+failed("server_is_overloaded")+"\n"), asked: 1, paid: true},
		{name: "a failure that nobody knows", accounts: 1, pool: opens(created, failed("quantum_flux_disruption")), asked: 1, paid: true},
		{name: "a chat that is too long", accounts: 1, pool: opens(failed("context_length_exceeded")), asked: 1},
		{name: "the same, by its type alone", accounts: 1, pool: opens(`{"type":"error","error":{"type":"context_length_exceeded"}}`), asked: 1},
		{name: "the same, in words alone", accounts: 1, pool: opens(`{"type":"response.failed","response":{"error":{"message":"Your input exceeds the context window of this model."}}}`), asked: 1},
		{name: "an answer", accounts: 1, pool: opens(created, `{"type":"response.output_item.added","item":{}}`, `{"type":"response.completed"}`), asked: 1},
		// The client got the first 512 bytes of it alone (found in the review of 2026-12-28).
		{name: "a long 400", accounts: 2, pool: saying(http.StatusBadRequest, "application/json", `{"error":{"message":"`+strings.Repeat("x", 900)+`"}}`), asked: 1},
		{name: "a model that Azure is to serve", accounts: 1, pool: poolSpent, body: model("GPT-5.3-codex"), change: some, asked: 1, paid: true},
		{name: "one of a family that it is to serve", accounts: 1, pool: poolSpent, body: model("GPT-5.6-sol"), change: some, asked: 1, paid: true},
		{name: "a model that it is not to serve", accounts: 1, pool: poolSpent, body: model("gpt-5"), change: some, asked: 1},
		{name: "a wrong key for Azure", accounts: 2, pool: poolSpent, azure: saying(http.StatusUnauthorized, "application/json", `{}`), asked: 2},
		{name: "one try alone, as asked for", accounts: 2, pool: saying(http.StatusRequestTimeout, "text/plain", "too slow"), headers: []string{subrouterNoRetryHeader, "1"}, asked: 1},
		// Azure would refuse it too, and be paid for that.
		{name: "a 400 in the shape of a stream", accounts: 1, pool: saying(http.StatusBadRequest, "text/event-stream", "data: "+failed("quantum_flux_disruption")+"\n\n"), asked: 1},
		{name: "the account that the caller names is spent", accounts: 2, pool: poolSpent, headers: []string{"X-Subrouter-Account-ID", "codex-account-0"}, asked: 1},
		{name: "a compaction, which Azure does not know", accounts: 1, pool: poolSpent, path: "/responses/compact", asked: 1},
		// One broken connection is no reason to pay and to leave the chat's cache (2026-12-28).
		{name: "a connection breaks", accounts: 1, pool: once(breaksOff, fromPool), asked: 2},
	} {
		t.Run(row.name, func(t *testing.T) {
			mayAsk := row.paid || row.azure != nil
			if row.azure == nil {
				row.azure = fromAzure
			}
			row.path, row.body = cmp.Or(row.path, "/responses"), cmp.Or(row.body, azureTurn)
			stage := newAzureStage(t, row.accounts, row.pool, row.azure, row.change)
			status, got, _, calls := stage.turn(t, row.path, row.body, row.headers...)
			own := httptest.NewRecorder()
			if row.paid {
				fromAzure(own, azureCall{}, 0)
			} else {
				row.pool(own, azureCall{}, row.asked-1)
			}
			if status != own.Code || got != own.Body.String() {
				t.Errorf("the client got %d %s, want %d %s", status, got, own.Code, own.Body)
			}
			pool := slices.DeleteFunc(keys(calls), func(key string) bool { return key == "azure-key" })
			if len(pool) != row.asked || len(calls) > len(pool) != mayAsk {
				t.Errorf("asked %v, want the pool %d times, and Azure: %v", keys(calls), row.asked, mayAsk)
			}
		})
	}
}

// A chat that is at Azure is refused a socket by a 426, after which Codex asks over HTTPS and Azure answers from its cache.
// With regional exits the socket opened at OpenAI, which cannot read what Azure has sealed (the review of 2026-12-29).
func TestAChatAtAzureGetsNoSocketThroughAnExit(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	stage := newAzureStage(t, 1, func(w http.ResponseWriter, call azureCall, nth int) {
		if down.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fromPool(w, call, nth)
	}, fromAzure, func(s *Server) {
		s.CodexEgress = &CodexEgressConfig{Proxies: []*url.URL{codexEgressTestProxy(t, "fra", new(atomic.Int32))}}
	})
	if _, got, _, _ := stage.turn(t, "/responses", azureTurn); !strings.Contains(got, "from Azure") {
		t.Fatalf("%s, want Azure while OpenAI fails", got)
	}
	down.Store(false)
	_, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(stage.url, "http")+"/responses", http.Header{"Session-Id": {"s"}})
	if err == nil || response == nil || response.StatusCode != http.StatusUpgradeRequired {
		t.Errorf("the chat's socket: %v, %v, want 426", response, err)
	}
}

// A turn that names its provider goes there or fails (sr az, sr openai): neither the pool nor the other provider answers
// in its place, and the chat's next turn is the pool's again.
func TestAForcedTurnGoesToItsProviderOrFails(t *testing.T) {
	two := func(s *Server) {
		openai := *s.AzureCodex.Endpoints[0].BaseURL
		openai.Path = "/v1"
		s.AzureCodex.Endpoints = append(s.AzureCodex.Endpoints, AzureCodexEndpoint{Name: "openai", BaseURL: &openai, APIKey: "openai-key"})
	}
	none := func(s *Server) { s.AzureCodex = nil }
	fails := saying(http.StatusBadRequest, "application/json", `{}`)
	for _, row := range []struct {
		name, azure, openai, path string
		list                      bool // it asks for a list, and sends nothing
		paid                      says
		change                    func(*Server)
		status                    int
		asked                     []string
		says                      string
	}{
		{name: "Azure", azure: "force", paid: fromAzure, change: two, status: http.StatusOK, asked: []string{"azure-key"}},
		{name: "Azure, which fails", azure: "force", paid: fails, change: two, status: http.StatusBadGateway, asked: []string{"azure-key"}},
		{name: "OpenAI", openai: "force", paid: fromAzure, change: two, status: http.StatusOK, asked: []string{"openai-key"}},
		{name: "OpenAI, which fails", openai: "force", paid: fails, change: two, status: http.StatusBadGateway, asked: []string{"openai-key"}},
		{name: "OpenAI without an endpoint", openai: "force", paid: fromAzure, status: http.StatusBadGateway},
		{name: "Azure without a setting", azure: "force", paid: fromAzure, change: none, status: http.StatusServiceUnavailable, says: "SUBROUTER_AZURE_CODEX_ENDPOINT"},
		{name: "both", azure: "force", openai: "force", paid: fromAzure, change: two, status: http.StatusBadRequest},
		{name: "a compaction", azure: "force", path: "/responses/compact", paid: fromAzure, status: http.StatusBadRequest},
		{name: "the list of models", azure: "force", path: "/v1/models", list: true, paid: fromAzure, status: http.StatusBadRequest},
	} {
		t.Run(row.name, func(t *testing.T) {
			stage := newAzureStage(t, 1, fromPool, row.paid, row.change)
			body := azureTurn
			if row.list {
				body = ""
			}
			status, got, _, calls := stage.turn(t, cmp.Or(row.path, "/responses"), body, "X-Subrouter-Azure", row.azure, "X-Subrouter-OpenAI", row.openai)
			if status != row.status || !slices.Equal(keys(calls), row.asked) || !strings.Contains(got, row.says) {
				t.Errorf("%d %s after asking %v, want %d after %v", status, got, keys(calls), row.status, row.asked)
			}
			if _, got, _, _ := stage.turn(t, "/responses", azureTurn); !strings.Contains(got, "from the pool") {
				t.Errorf("the next turn got %s", got)
			}
		})
	}
}

// Azure's models are older than ChatGPT's, and it cannot open what OpenAI has sealed. It names what it does not take, and
// that alone is left out, but never what somebody said. The next turn leaves it out at once: a long chat would go up twice.
func TestAzureGetsATurnThatItCanRead(t *testing.T) {
	refuses := func(part, why string) says {
		return func(w http.ResponseWriter, call azureCall, nth int) {
			if strings.Contains(call.body, part) {
				saying(http.StatusBadRequest, "application/json", `{"error":`+why+`}`)(w, call, nth)
				return
			}
			fromAzure(w, call, nth)
		}
	}
	const said = `{"type":"message","role":"user","content":[{"type":"input_text","text":"fix the bug"}]}`
	long := strings.Replace(said, "fix the bug", strings.Repeat("a chat that is longer than the part of it that is looked into. ", 1<<15), 1)
	for _, row := range []struct {
		name, fields, input string
		azure               says
		left, leftInput     string // what Azure gets in the end. Without a word here it is what was sent
		tries, next         int    // times that Azure is asked for this turn, and for the next one: 0 where it refuses for good
		packed              bool
	}{
		{name: "a value", fields: `"reasoning":{"effort":"high","context":"all_turns"}`, input: said,
			azure: refuses("all_turns", `{"code":"unsupported_value","param":"reasoning.context"}`),
			left:  `"reasoning":{"effort":"high"}`, tries: 2, next: 1},
		{name: "a setting of an item", input: said + `,{"type":"custom_tool_call","namespace":"mcp","name":"search"}`,
			azure:     refuses("namespace", `{"code":"unknown_parameter","param":"input[1].namespace"}`),
			leftInput: said + `,{"type":"custom_tool_call","name":"search"}`, tries: 2, next: 1},
		// A summary that somebody can read stays, and so does the wish for sealed reasoning of Azure's own.
		{name: "sealed items", fields: `"include":["reasoning.encrypted_content"]`,
			input:     said + `,{"type":"reasoning","encrypted_content":"x","summary":[]},{"type":"compaction","encrypted_content":"x"},{"type":"reasoning","encrypted_content":"x","summary":[{"text":"read"}]}`,
			azure:     refuses(`"encrypted_content":"`, `{"code":"invalid_encrypted_content","param":null,"message":"could not be verified"}`),
			leftInput: said + `,{"type":"reasoning","summary":[{"text":"read"}]}`, tries: 2, next: 1},
		{name: "what somebody said", input: said, azure: refuses("fix the bug", `{"code":"unsupported_value","param":"input[0].content"}`), tries: 1},
		{name: "a whole item", input: said, azure: refuses("fix the bug", `{"code":"unsupported_value","param":"input[0]"}`), tries: 1},
		{name: "a setting that is not there", fields: `"reasoning":{"effort":"high"}`, input: said, azure: refuses("fix the bug", `{"code":"unknown_parameter","param":"reasoning.context"}`), tries: 1},
		{name: "an item that is not there", input: said, azure: refuses("fix the bug", `{"code":"unknown_parameter","param":"input[9].namespace"}`), tries: 1},
		{name: "a seal that is not there", input: said, azure: refuses("fix the bug", `{"code":"invalid_encrypted_content"}`), tries: 1},
		// Codex packs a long chat, and just the long ones were refused for their size.
		{name: "a long chat, packed", input: long, azure: fromAzure, tries: 1, next: 1, packed: true},
		{name: "a connection that breaks", input: said, azure: once(breaksOff, fromAzure), tries: 2, next: 1},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			turn := func(fields, input string) string {
				return `{"model":"gpt-5.6-codex","prompt_cache_key":"the client's own",` + strings.TrimPrefix(fields+",", ",") + `"input":[` + input + `]}`
			}
			stage := newAzureStage(t, 1, poolSpent, row.azure, func(s *Server) { // Azure has no such model, but one for all others
				s.AzureCodex.Endpoints[0].Deployments = map[string]string{AzureCodexDefaultDeploymentKey: "codex-deployment"}
			})
			body, headers := turn(row.fields, row.input), []string{"X-Subrouter-Session", "s"}
			if row.packed {
				packer, err := zstd.NewWriter(nil)
				if err != nil {
					t.Fatal(err)
				}
				body, headers = string(packer.EncodeAll([]byte(body), nil)), append(headers, "Content-Encoding", "zstd")
			}
			status, got, _, calls := stage.turn(t, "/responses", body, headers...)
			if served := strings.Contains(got, "from Azure"); served != (row.next > 0) || len(calls) != 1+row.tries {
				t.Fatalf("%d %s after asking %v, want Azure asked %d times", status, got, keys(calls), row.tries)
			}
			if row.next == 0 {
				return
			}
			var want, last any
			_ = json.Unmarshal([]byte(strings.Replace(turn(cmp.Or(row.left, row.fields), cmp.Or(row.leftInput, row.input)), "gpt-5.6-codex", "codex-deployment", 1)), &want)
			if sent := calls[len(calls)-1].body; json.Unmarshal([]byte(sent), &last) != nil || !reflect.DeepEqual(last, want) {
				t.Errorf("Azure got %.600s", sent)
			}
			if _, _, _, calls := stage.turn(t, "/responses", body, headers...); len(calls) != row.next {
				t.Errorf("the next turn asked %v, want Azure once", keys(calls))
			}
		})
	}
}

// A limit that comes inside a 200 rests the account that sent it, which a layer below may have changed.
func TestALimitInsideAnAnswerRestsTheAccountThatSentIt(t *testing.T) {
	stage := newAzureStage(t, 3, func(w http.ResponseWriter, call azureCall, nth int) {
		switch nth {
		case 0:
			poolSpent(w, call, nth)
		case 1:
			opens(`{"type":"response.failed","response":{"error":{"message":"You hit your spend cap set by the owner of your workspace."}}}`)(w, call, nth)
		default:
			fromPool(w, call, nth)
		}
	}, fromAzure, startsOnTheFirst)
	_, got, _, asked := stage.turn(t, "/responses", azureTurn)
	if len(asked) != 3 || !strings.Contains(got, "from the pool") {
		t.Fatalf("%s after asking %v, want the third account", got, keys(asked))
	}
	for n := range 8 {
		_, _, _, calls := stage.turn(t, "/responses", strings.Replace(azureTurn, `"s"`, fmt.Sprintf(`"%d"`, n), 1))
		if len(calls) != 1 || calls[0].key != asked[2].key {
			t.Errorf("new chat %d asked %v, want the account that is left: %v are spent", n, keys(calls), keys(asked[:2]))
		}
	}
}

func startsOnTheFirst(s *Server) {
	s.SchedulerRef = selectacct.NewSchedulerRef(s.Scheduler)
	_, _ = s.Sessions.Put("codex", "s", "codex-account-0", "")
}

// A turn that lost its sealed items and then meets a limit goes to the next account as it is now. It was made anew from
// what the client had sent, and the client got a 400 although an account had room.
// Nothing else hears it when what another provider sealed stays in the turn, here or at the next account.
func TestARepairedTurnStaysRepairedOnTheNextAccount(t *testing.T) {
	stage := newAzureStage(t, 2, func(w http.ResponseWriter, call azureCall, nth int) {
		switch {
		case strings.Contains(call.body, `"encrypted_content":"`):
			saying(http.StatusBadRequest, "application/json", `{"error":{"code":"invalid_encrypted_content","param":null}}`)(w, call, nth)
		case call.key == "oauth-token-0":
			poolSpent(w, call, nth)
		default:
			fromPool(w, call, nth)
		}
	}, fromAzure, startsOnTheFirst)
	_, got, _, calls := stage.turn(t, "/responses", strings.Replace(azureTurn, `"input":[]`, `"input":[{"role":"user","content":"carry on"},{"type":"reasoning","encrypted_content":"x","summary":[]}]`, 1))
	if !strings.Contains(got, "from the pool") || !slices.Equal(keys(calls), []string{"oauth-token-0", "oauth-token-0", "oauth-token-1"}) || !strings.Contains(calls[2].body, "carry on") {
		t.Fatalf("%s after asking %+v", got, calls)
	}
}

// Each Codex asks for the list of models all the time, and all of it has one session. Written down, it made one
// transcript of 30 GB and filled the disk of a team's server.
func TestTheListOfModelsLeavesNoTranscript(t *testing.T) {
	dir := t.TempDir()
	transcripts := transcript.NewRecorder(dir)
	stage := newAzureStage(t, 1, fromPool, fromAzure, func(s *Server) { s.Transcripts = transcripts })
	written := func(path, body string) (n int) {
		if status, got, _, _ := stage.turn(t, path, body); status != http.StatusOK {
			t.Fatalf("%d %s", status, got)
		}
		if err := transcripts.Flush(); err != nil {
			t.Fatal(err)
		}
		_ = filepath.WalkDir(dir, func(_ string, f os.DirEntry, _ error) error {
			if !f.IsDir() {
				n++
			}
			return nil
		})
		return n
	}
	if n := written("/v1/models?client_version=1", ""); n != 0 {
		t.Errorf("it left %d files", n)
	}
	if written("/responses", azureTurn) == 0 {
		t.Error("a turn leaves none either, so this shows nothing")
	}
}

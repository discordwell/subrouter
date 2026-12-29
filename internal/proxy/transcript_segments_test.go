package proxy

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/tenant"
	"github.com/discordwell/subrouter/internal/transcript"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/gorilla/websocket"
	"github.com/klauspost/compress/zstd"
)

// container is a made-up one at Azure, with the part of its interface that the recorder and the exporter use. It checks each block's
// sum, as Azure does.
type container struct {
	url           string
	mu            sync.Mutex
	staged, blobs map[string][]byte
}

func newContainer(t *testing.T) *container {
	c := &container{staged: map[string][]byte{}, blobs: map[string][]byte{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		name, sum := strings.TrimPrefix(r.URL.Path, "/"), md5.Sum(body)
		c.mu.Lock()
		defer c.mu.Unlock()
		what := r.Method + " " + r.URL.Query().Get("comp")
		if said := r.Header.Get("Content-MD5"); said != "" && said != base64.StdEncoding.EncodeToString(sum[:]) {
			what = "another sum"
		}
		switch what {
		case "PUT block":
			c.staged[name+r.URL.Query().Get("blockid")] = body
		case "PUT blocklist":
			var list struct{ Latest []string }
			whole := []byte{}
			if xml.Unmarshal(body, &list) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			for _, id := range list.Latest {
				if c.staged[name+id] == nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				whole = append(whole, c.staged[name+id]...)
			}
			c.blobs[name] = whole
		case "PUT ":
			c.blobs[name] = body
		case "GET ":
			var from, to int
			if _, err := fmt.Sscanf(r.Header.Get("x-ms-range"), "bytes=%d-%d", &from, &to); err != nil || to >= len(c.blobs[name]) {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(c.blobs[name][from : to+1])
			return
		default:
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(server.Close)
	c.url = server.URL + "/calls"
	return c
}

// in is what lies in a folder of the container, by name.
func (c *container) in(folder string) map[string][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	found := maps.Clone(c.blobs)
	maps.DeleteFunc(found, func(name string, _ []byte) bool { return !strings.HasPrefix(name, "calls"+folder) })
	return found
}

func (c *container) client(t *testing.T, folder string) *transcript.AzureBlobClient {
	t.Helper()
	client, err := transcript.NewAzureBlobClient(transcript.AzureBlobClientConfig{Destination: c.url + folder, SASToken: "sv=test", MaxBytesPerSecond: -1})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// recorder is `--transcripts` into the container.
func (c *container) recorder(t *testing.T, how transcript.SegmentConfig) *transcript.Recorder {
	t.Helper()
	how.Uploader, how.Host = c.client(t, ""), "test-router"
	recorder, err := transcript.NewSegmentRecorder(how)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = recorder.Close() })
	return recorder
}

// calls is each call of a folder, read back as `subrouter transcripts export` does: from its row of the index and the ranges that
// the row names.
func (c *container) calls(t *testing.T, folder string) (all []transcript.CallBodies) {
	t.Helper()
	client := c.client(t, folder)
	for _, index := range c.in(folder + "/index/v1/") {
		if err := transcript.ReadIndexRows(bytes.NewReader(index), func(row transcript.IndexRow) error {
			call, err := transcript.ExportCall(row, func(blob string, offset, length int64) ([]byte, error) {
				return client.ReadRange(context.Background(), blob, offset, length)
			})
			if err != nil || !call.Verified {
				t.Errorf("folder %q: %s does not come back whole (%v): %+v", folder, row.RequestID, err, row)
				return nil
			}
			all = append(all, call)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	return all
}

// recorded is a daemon that keeps its calls, in front of a provider.
func recorded(t *testing.T, recorder *transcript.Recorder, provider http.HandlerFunc) Server {
	t.Helper()
	upstream := httptest.NewServer(provider)
	t.Cleanup(upstream.Close)
	return Server{
		Upstream: mustParseURL(t, upstream.URL), Sessions: newSessionStore(t), Scheduler: selectacct.NewScheduler(nil), MaxBodyBytes: 32 << 20, Transcripts: recorder,
		Accounts: []accounts.Account{{ID: "operator@example.com", AuthMode: accounts.AuthModeOAuth, Token: "operators-login"}},
	}
}

// Each body comes back to the byte, whatever the format makes of it on the way: a chat that grows is kept as what changed since its
// last turn, a packed body as its text, and a socket's messages as calls. The row says whose call it was and what it cost.
func TestSegmentTranscriptsRebuildEveryBodyExactly(t *testing.T) {
	t.Parallel()
	store, upgrader := newContainer(t), websocket.Upgrader{}
	recorder := store.recorder(t, transcript.SegmentConfig{FrameBytes: 64 << 10, BlockBytes: 32 << 10, WhoIs: func(_ context.Context, from string) (string, string, bool) {
		return "a-laptop", "a@example.com", strings.HasPrefix(from, "127.0.0.1:")
	}})
	ends := func(turn []byte) string { // each answer another
		return fmt.Sprintf(`{"type":"response.completed","response":{"model":"gpt-test","status":"completed","usage":{"input_tokens":%d,"output_tokens":7}}}`, len(turn))
	}
	const thinks = "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"reasoning\",\"encrypted_content\":\"gAAAAopaque\",\"summary\":[{\"text\":\"plan\"}]}}\n\ndata: {\"delta\":\"héllo ✓\"}\n\nevent: response.completed\ndata: "
	daemon := newProxyTestServer(t, recorded(t, recorder, func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			turn, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, thinks+ends(turn)+"\n\n")
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			kind, turn, err := conn.ReadMessage()
			if err != nil || conn.WriteMessage(kind, []byte(ends(turn))) != nil {
				return
			}
		}
	}).Handler())
	defer daemon.Close()

	sum := func(body []byte) string { return fmt.Sprintf("%x", sha256.Sum256(body)) }
	said, about := map[string]string{}, map[string]string{} // by the sum of each request: that of its answer, and what its row says
	post := func(path, chat, encoding, row string, body []byte) {
		t.Helper()
		wire := body
		if encoding != "" {
			packer, _ := zstd.NewWriter(nil)
			wire = packer.EncodeAll(body, nil)
		}
		request, _ := http.NewRequest(http.MethodPost, daemon.URL+path, bytes.NewReader(wire))
		request.Header = http.Header{"Content-Type": {"application/json"}, "X-Codex-Window-Id": {chat}}
		if encoding != "" {
			request.Header.Set("Content-Encoding", encoding)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		answer, _ := io.ReadAll(response.Body)
		said[sum(body)], about[sum(body)] = sum(answer), row
	}
	// The history grows, a mark moves in the middle, and the end is long and always the same.
	history, tools := "", strings.Repeat(`{"name":"tool","description":"a long tool description, repeated"},`, 3000)
	for turn, encoding := range []string{"", "", "", "zstd"} {
		history += fmt.Sprintf(`{"role":"user","content":"turn %d: %s"},`, turn, strings.Repeat("ünïcode ", 200+turn))
		post("/v1/responses", "http:0", encoding, "http http:0 client xhigh "+encoding+" 11 4 1",
			fmt.Appendf(nil, `{"cache_marker_at":%d,"reasoning":{"effort":"xhigh"},"input":[%s{}],"tools":[%s{}]}`, turn, history, tools))
	}
	post("/v1/other", "http:0", "", "http http:0 client   11 4 1", []byte(`{"note":"a path of which nothing is known"}`))
	conn, opened, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(daemon.URL, "http")+"/v1/responses", http.Header{"X-Codex-Window-Id": {"socket:0"}})
	if err != nil {
		t.Fatal(err)
	}
	opened.Body.Close()
	long := strings.Repeat("more than a frame holds ", 4000) // so that the second message builds on what lies in another frame
	for _, more := range []string{"", `,"next"`} {
		turn := []byte(`{"type":"response.create","input":["` + long + `"` + more + `]}`)
		if err := conn.WriteMessage(websocket.TextMessage, turn); err != nil {
			t.Fatal(err)
		}
		_, answer, err := conn.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		said[sum(turn)], about[sum(turn)] = sum(answer), "websocket socket:0 client   0 0 0"
	}
	conn.Close()
	recorder.SealSegment()

	got := map[string]string{}
	for _, call := range store.calls(t, "") {
		row, answer := call.Row, call.Response
		if row.Kind == "websocket" {
			answer = call.Messages[len(call.Messages)-1].Message
		}
		got[call.Request.SHA256] = answer.SHA256
		is := fmt.Sprint(row.Kind, " ", row.ClientSessionID, " ", row.SessionGrouping, " ", row.ReasoningEffort, " ", row.RequestEncoding, " ", row.ReasoningEncryptedBytes, " ", row.ReasoningSummaryChars, " ", row.ThinkingBlocks)
		if is != about[call.Request.SHA256] || !row.Complete || row.OutputTokens != 7 || row.ClientNode != "a-laptop" || row.ClientUser != "a@example.com" || row.ClientIP != "127.0.0.1" || row.ServedBy != "" {
			t.Errorf("the row says %q, want %q, of a call of a@example.com: %+v", is, about[call.Request.SHA256], row)
		}
	}
	if !maps.Equal(got, said) {
		t.Errorf("of %d calls %d came back, or with other bodies:\n%v\nwant\n%v", len(said), len(got), got, said)
	}
	// A segment can be read whole as well, without its index.
	whole := transcript.NewSegmentExporter(nil)
	for name, segment := range store.in("/bodies/v1/") {
		decoder, err := transcript.NewSegmentDecoder(bytes.NewReader(segment))
		if err != nil {
			t.Fatal(err)
		}
		if err := whole.ReadSegment(name, decoder); err != nil {
			t.Fatal(err)
		}
		decoder.Close()
	}
	whole.Finish()
	if stats := whole.Stats; stats.Failed() || stats.DeltaBodies < 3 || stats.MissingFooters != 0 {
		t.Errorf("read whole: %+v", stats)
	}
}

// The README promises that a container gets every model call. Until 2026-12-29 it got none that another box answered, and none of a
// tenant. A tenant's lie in a folder of their own, with an index of its own.
func TestAContainerGetsEveryCall(t *testing.T) {
	store := newContainer(t)
	recorder := store.recorder(t, transcript.SegmentConfig{})
	rig := newExchangeRig(t, exchangeRigOptions{peer: true, recorder: recorder})
	rig.turn(t, "/v1/messages", "at-another-box", "secret-of-the-client")
	const answer = `{"model":"m","usage":{"input_tokens":3,"output_tokens":4}}`
	base := recorded(t, recorder, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, answer) })
	base.LocalProxyToken = "proxy-token"
	base.Bedrock = &BedrockConfig{Regions: []string{"us-east-1"}, Credentials: staticBedrockCreds(), Transport: bedrockRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(answer))}, nil
	})}
	registry := tenant.NewRegistry(t.TempDir())
	created, key, err := registry.Create("alpha")
	if err != nil {
		t.Fatal(err)
	}
	writeTenantAPIKeyAccount(t, registry, created.ID, "apikey:a", "sk-tenant")
	handler := (&MultiTenant{Base: base, Registry: registry}).Handler(base.Handler())
	for chat, path := range map[string]string{
		"the-operators": "/v1/responses", "the-tenants": "/t/" + key + "/v1/responses", "at-bedrock": "/bedrock/model/anthropic.claude/invoke",
	} {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"input":"`+chat+`"}`))
		r.Header = http.Header{"Content-Type": {"application/json"}, "X-Subrouter-Session": {chat}, "Authorization": {"Bearer proxy-token"}}
		w := httptest.NewRecorder()
		if handler.ServeHTTP(w, r); w.Code != http.StatusOK {
			t.Fatalf("calibration: %s = %d %s", chat, w.Code, w.Body)
		}
	}
	recorder.SealSegment()
	for folder, want := range map[string]map[string]string{
		"":                       {"at-another-box": "peer:box", "the-operators": "operator@example.com", "at-bedrock": "bedrock-gateway"},
		"/tenants/" + created.ID: {"the-tenants": "apikey:a"},
	} {
		got := map[string]string{}
		for _, call := range store.calls(t, folder) {
			if got[call.Row.SessionID] = call.Row.ServingAccount; call.Row.Status != http.StatusOK || call.Row.OutputTokens == 0 || call.Row.Account != call.Row.ServingAccount {
				t.Errorf("folder %q: the row of %s says %+v", folder, call.Row.SessionID, call.Row)
			}
		}
		if !maps.Equal(got, want) {
			t.Errorf("folder %q holds the calls of %v, want %v", folder, got, want)
		}
	}
}

// A chat that rests is in the container, with its row, while another one never pauses.
func TestSegmentTranscriptsCommitIdleSessionsUnderSteadyTraffic(t *testing.T) {
	t.Parallel()
	store := newContainer(t)
	recorder := store.recorder(t, transcript.SegmentConfig{IdleSeal: 300 * time.Millisecond, IndexFlush: 300 * time.Millisecond})
	daemon := recorded(t, recorder, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"usage":{"output_tokens":1}}`)
	}).Handler()
	turn := func(chat string) {
		r := requestFromHere(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":"hi"}`))
		r.Header = http.Header{"Content-Type": {"application/json"}, "X-Subrouter-Session": {chat}}
		daemon.ServeHTTP(httptest.NewRecorder(), r)
	}
	turn("rests")
	for until := time.Now().Add(20 * time.Second); len(store.in("/index/v1/")) == 0; turn("busy") {
		if time.Now().After(until) {
			t.Fatalf("the chat that rests is not in the container, which has %d files", len(store.in("")))
		}
	}
	if calls := store.calls(t, ""); len(calls) != 1 || calls[0].Row.SessionID != "rests" {
		t.Errorf("beside a chat that never pauses the container has %+v", calls)
	}
}

// What lies in somebody's container is read by every later build. In testdata is one as the build of 2026-12-29 wrote it, and it is
// never written anew: a chat of two turns, of which the second is kept as what it adds to the first.
func TestAContainerOfAnOlderBuildIsReadToTheByte(t *testing.T) {
	store := newContainer(t)
	if old, err := os.ReadFile("testdata/container-2026-12-29.json"); err != nil || json.Unmarshal(old, &store.blobs) != nil {
		t.Fatal(err)
	}
	got, want := map[string]string{}, map[string]string{}
	for _, call := range store.calls(t, "") {
		got[call.Request.SHA256] = fmt.Sprint(call.Row.SessionID, " ", call.Row.ServingAccount, " ", call.Row.OutputTokens, " ", call.Response.SHA256)
	}
	for _, turn := range olderTurns() {
		want[fmt.Sprintf("%x", sha256.Sum256([]byte(turn)))] = fmt.Sprintf("chat operator@example.com 4 %x", sha256.Sum256([]byte(`{"model":"m","usage":{"input_tokens":3,"output_tokens":4}}`)))
	}
	if !maps.Equal(got, want) {
		t.Errorf("its calls are\n%v, want\n%v", got, want)
	}
}

func olderTurns() []string {
	history := strings.Repeat(`{"role":"user","content":"a line of a long chat"},`, 40)
	return []string{`{"input":[` + history + `"one"]}`, `{"input":[` + history + `"one","two"]}`}
}

package session

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// jsonPairs is an object with its keys in document order, repeated ones kept.
type jsonPairs []jsonPair

type jsonPair struct {
	key   string
	value any
}

// orderedJSON decodes data as encoding/json would, but for jsonPairs. Its
// error is encoding/json's.
func orderedJSON(data []byte) (any, error) {
	var whole any
	if err := json.Unmarshal(data, &whole); err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	var value func() any
	value = func() any {
		token, _ := decoder.Token()
		switch token {
		case json.Delim('{'):
			pairs := jsonPairs{}
			for decoder.More() {
				key, _ := decoder.Token()
				pairs = append(pairs, jsonPair{key.(string), value()})
			}
			_, _ = decoder.Token()
			return pairs
		case json.Delim('['):
			list := []any{}
			for decoder.More() {
				list = append(list, value())
			}
			_, _ = decoder.Token()
			return list
		}
		return token
	}
	return value(), nil
}

// treeSearchID, treeSearchModel and ownServiceTier are the rules of
// walkJSONFields, written over a decoded tree.
func treeSearchID(value any) string {
	if pairs, ok := value.(jsonPairs); ok {
		for _, pair := range pairs {
			if _, ok := jsonCandidates[strings.ToLower(pair.key)]; ok {
				if text, ok := pair.value.(string); ok && strings.TrimSpace(text) != "" {
					return strings.TrimSpace(text)
				}
			}
		}
	}
	return firstNested(value, treeSearchID)
}

func treeSearchModel(value any) string {
	if pairs, ok := value.(jsonPairs); ok {
		for _, pair := range pairs {
			if text, ok := pair.value.(string); ok && pair.key == "model" {
				return NormalizeModel(text)
			}
		}
	}
	return firstNested(value, treeSearchModel)
}

func ownServiceTier(value any) string {
	pairs, _ := value.(jsonPairs)
	for _, pair := range pairs {
		if text, ok := pair.value.(string); ok && pair.key == "service_tier" {
			return normalizeServiceTier(text)
		}
	}
	return ""
}

func firstNested(value any, search func(any) string) string {
	var children []any
	switch typed := value.(type) {
	case jsonPairs:
		for _, pair := range typed {
			children = append(children, pair.value)
		}
	case []any:
		children = typed
	}
	for _, child := range children {
		if found := search(child); found != "" {
			return found
		}
	}
	return ""
}

func randomJSONValue(rng *rand.Rand, depth int) string {
	keys := []string{"model", "Model", "session_id", "SESSION_ID", "conversation_id", "thread_id", "Thread_Id",
		`model`, `session_id`, "input", "content", "metadata", "x", "type", "service_tier", "ſession_id", "sessİon_id"}
	strs := []string{`""`, `"  "`, `"a"`, `" b "`, `"c\"d"`, `"é"`, `"gpt-5"`, `"claude-fable-5"`, `"Priority"`, `"` + strings.Repeat("m", 257) + `"`}
	if depth <= 0 {
		switch rng.Intn(4) {
		case 0:
			return strs[rng.Intn(len(strs))]
		case 1:
			return []string{"1", "-2.5e3", "true", "false", "null", "0"}[rng.Intn(6)]
		case 2:
			return "{}"
		default:
			return "[]"
		}
	}
	switch rng.Intn(3) {
	case 0:
		var b strings.Builder
		b.WriteString("{")
		for i, n := 0, rng.Intn(5); i < n; i++ {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString(`"` + keys[rng.Intn(len(keys))] + `": `)
			b.WriteString(randomJSONValue(rng, depth-1))
		}
		b.WriteString("}")
		return b.String()
	case 1:
		var b strings.Builder
		b.WriteString("[ ")
		for i, n := 0, rng.Intn(4); i < n; i++ {
			if i > 0 {
				b.WriteString(" ,\n")
			}
			b.WriteString(randomJSONValue(rng, depth-1))
		}
		b.WriteString("]")
		return b.String()
	default:
		return randomJSONValue(rng, 0)
	}
}

// checkWalkMatchesTreeSearch asks the walk for every field at once and for each
// alone. A document that is not JSON must only not break it.
func checkWalkMatchesTreeSearch(t *testing.T, data []byte) {
	t.Helper()
	value, err := orderedJSON(data)
	all, ok := walkJSONFields(data, everyBodyField)
	model, _ := walkJSONFields(data, bodyModel)
	id, _ := walkJSONFields(data, bodyID)
	tier, _ := walkJSONFields(data, bodyServiceTier)
	if err != nil {
		return
	}
	if !ok {
		t.Fatalf("the walk rejects JSON: %q", data)
	}
	if want := treeSearchID(value); all.id != want || id.id != want {
		t.Fatalf("id %q, alone %q, want %q for %q", all.id, id.id, want, data)
	}
	if want := treeSearchModel(value); all.model != want || model.model != want {
		t.Fatalf("model %q, alone %q, want %q for %q", all.model, model.model, want, data)
	}
	if want := ownServiceTier(value); all.serviceTier != want || tier.serviceTier != want {
		t.Fatalf("service tier %q, alone %q, want %q for %q", all.serviceTier, tier.serviceTier, want, data)
	}
}

func TestWalkJSONFieldsMatchesTreeSearch(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for range 20000 {
		body := randomJSONValue(rng, 1+rng.Intn(5))
		checkWalkMatchesTreeSearch(t, []byte(body))
		checkWalkMatchesTreeSearch(t, []byte(body[:rng.Intn(len(body)+1)]))
	}
	for _, body := range []string{
		codexResponsesBody,
		string(realisticCodexBody(64 << 10)),
		`{"n":1e-400,"model":"x"}`,
		` null `,
		"{\"model\":\"a\xffb\",\"session_id\":\"\xff\"}",
		"{\"mod\xffel\":\"a\",\"model\":\"b\"}",
		"{\"session_id\\u0000\":\"a\",\"thread_id\":\"b\"}",
		`{"SESSION_ID": false,"Thread_Id": -2.5e3,"sessİon_id": "c\"d","Thread_Id": "é"}`,
		`{"m\u006fdel":"x","service_tier":null}`,
	} {
		checkWalkMatchesTreeSearch(t, []byte(body))
	}
}

func FuzzWalkJSONFields(f *testing.F) {
	f.Add([]byte(codexResponsesBody))
	f.Add([]byte(`{"a":{"session_id":"deep"},"session_id":"top","model":{"model":"m"}}`))
	f.Add([]byte(`[{"thread_id":" t "},{"model":"  "}]`))
	f.Add([]byte(`{"model":"m","service_tier":"flex","x":`))
	f.Fuzz(func(t *testing.T, data []byte) {
		checkWalkMatchesTreeSearch(t, data)
	})
}

// The walk recurses, and nothing checks a body before it. Go cannot recover
// from a stack overflow: one request would end the daemon.
func TestABodyOfNothingButBracketsDoesNotEndTheProcess(t *testing.T) {
	for _, opening := range []string{"[", `{"a":`} {
		body := []byte(strings.Repeat(opening, 32<<20/len(opening)))
		if found, ok := walkJSONFields(body, bodyModel); ok || found.model != "" {
			t.Fatalf("found %+v, %t in %d times %q", found, ok, 32<<20/len(opening), opening)
		}
	}
}

// Claude Code names the model before the conversation. The answer must not
// cost a read of the conversation, which was 21% of a box's processor time.
func TestTheModelIsFoundWithoutReadingTheConversation(t *testing.T) {
	body := NewBody([]byte(`{"model":"claude-opus-5-5","messages":[` + strings.Repeat(`{"role":"user","content":"hi"},`, 1<<16) + `not JSON at all`))
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set("Content-Type", "application/json")
	body.Attach(req)
	var model string
	perCall := testing.Benchmark(func(b *testing.B) {
		for b.Loop() {
			body.inspections = inspectionCache{}
			model = ExtractModel(req, 1<<20)
		}
	}).NsPerOp()
	if model != "claude-opus-5-5" {
		t.Fatalf("model = %q", model)
	}
	if perCall > int64(100*time.Microsecond) {
		t.Fatalf("finding the first key of a %d-byte body took %s", body.Size(), time.Duration(perCall))
	}
}

// A conversation longer than --max-body-bytes used to lose its session id and
// fall back to a per-client hash, so its account stickiness broke exactly when
// the conversation was longest. Bodies that fit the model-scan buffer are now
// walked whole.
func TestExtractReadsSessionFromBodiesPastMaxBodyBytes(t *testing.T) {
	body := realisticCodexBody(3 << 20)
	for _, encoding := range []string{"", "gzip", "zstd"} {
		for _, chunked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/chunked=%t", encoding, chunked), func(t *testing.T) {
				wire := encodeBody(t, encoding, body)
				req := encodedJSONRequest(wire, encoding)
				if chunked {
					req.ContentLength = -1
				}
				if got := ExtractID(req, 1<<20); got != benchSessionID {
					t.Fatalf("ExtractID = %q, want %q", got, benchSessionID)
				}
				if got := ExtractModel(req, 1<<20); got != "gpt-5.3-codex" {
					t.Fatalf("ExtractModel = %q, want gpt-5.3-codex", got)
				}
				forwarded, err := io.ReadAll(req.Body)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(forwarded, wire) {
					t.Fatalf("forwarded body changed: got %d bytes, want %d", len(forwarded), len(wire))
				}
			})
		}
	}
}

// Past the buffer the body is not held whole: the id falls back and the model
// comes from the textual scan of the buffered prefix, as before.
func TestExtractFallsBackPastInspectionBuffer(t *testing.T) {
	body := realisticCodexBody(int(modelScanMaxBodyBytes) + 1<<20)
	req := encodedJSONRequest(body, "")
	if got, want := ExtractID(req, 1<<20), fallbackID(req); got != want {
		t.Fatalf("ExtractID = %q, want fallback %q", got, want)
	}
	if got := ExtractModel(req, 1<<20); got != "gpt-5.3-codex" {
		t.Fatalf("ExtractModel = %q, want gpt-5.3-codex", got)
	}
	forwarded, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(forwarded, body) {
		t.Fatalf("forwarded body changed: got %d bytes, want %d", len(forwarded), len(body))
	}
}

type countingReadCloser struct {
	reader io.Reader
	bytes  int
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.reader.Read(p)
	c.bytes += n
	return n, err
}

func (c *countingReadCloser) Close() error { return nil }

// The handler asks for the id and the model several times, some of them on a
// clone of the request. The body is prefetched and inspected once, never
// rewrapped, and inspecting the clone must not consume the bytes the original
// request forwards.
func TestExtractInspectsBodyOnce(t *testing.T) {
	wire := encodeBody(t, "zstd", realisticCodexBody(64<<10))
	req := encodedJSONRequest(wire, "zstd")
	counter := &countingReadCloser{reader: bytes.NewReader(wire)}
	req.Body = counter
	_ = ExtractID(req, 1<<20)
	inspected, ok := req.Body.(*inspectedBody)
	if !ok {
		t.Fatalf("body is %T after inspection", req.Body)
	}
	routing := req.Clone(context.Background())
	for range 3 {
		_ = ExtractModel(routing, 1<<20)
		_ = ExtractID(req, 1<<20)
	}
	if req.Body != inspected || routing.Body != inspected {
		t.Fatal("repeated extraction rewrapped the body")
	}
	if counter.bytes != len(wire) {
		t.Fatalf("original body read %d bytes, want %d", counter.bytes, len(wire))
	}
	forwarded, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(forwarded, wire) {
		t.Fatalf("forwarded body changed after clone inspection: got %d bytes, want %d", len(forwarded), len(wire))
	}
}

// A replaced body is inspected afresh rather than answered from the cache.
func TestExtractReinspectsReplacedBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"session_id":"one","model":"m1"}`))
	req.Header.Set("Content-Type", "application/json")
	if got := ExtractID(req, 1<<20); got != "one" {
		t.Fatalf("ExtractID = %q, want one", got)
	}
	replacement := `{"session_id":"two","model":"m2"}`
	req.Body = io.NopCloser(strings.NewReader(replacement))
	if got := ExtractModel(req, 1<<20); got != "m2" {
		t.Fatalf("ExtractModel after replacement = %q, want m2", got)
	}
	if got := ExtractID(req, 1<<20); got != "two" {
		t.Fatalf("ExtractID after replacement = %q, want two", got)
	}
	forwarded, _ := io.ReadAll(req.Body)
	if string(forwarded) != replacement {
		t.Fatalf("forwarded %q, want %q", forwarded, replacement)
	}
}

package session

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// The agents' own programs choose these headers, and no agent in internal/edge sends them: it names its chat with
// X-Subrouter-Session. Codex numbers its windows behind the thread, and the number changes while the chat goes on. A
// chat that was split so went back from Azure to OpenAI, which could not read its reasoning.
func TestWhatTheHeadersOfEachAgentSay(t *testing.T) {
	const thread = "01a01631-d346-72f2-bad8-c41e46d4e136"
	for _, c := range []struct{ header, value, agent, id string }{
		{"X-Claude-Code-Session-Id", "claude-session", "claude", "claude-session"},
		{"User-Agent", "claude-cli/2.1.141 (external, sdk-cli)", "claude", ""},
		{"Session-Id", thread, "codex", thread},
		{"X-Codex-Window-ID", thread + ":0", "codex", thread},
		{"X-Codex-Window-ID", thread + ":56", "codex", thread},
		{"X-Codex-Window-ID", "internal:codex-model-catalog", "codex", "internal:codex-model-catalog"},
		{"X-Codex-Window-ID", "trailing:", "codex", "trailing:"},
		{"Idempotency-Key", "of-one-request", "codex", ""}, // the front must not take it for a chat
	} {
		r := httptest.NewRequest("POST", "/", nil)
		r.Header.Set(c.header, c.value)
		if agent, id := ExtractAgentType(r), ExtractRoutingID(r); agent != c.agent || id != c.id || id != "" && ExtractID(r, 1<<20) != id {
			t.Errorf("%s: %s is agent %q and chat %q, for the daemon %q", c.header, c.value, agent, id, ExtractID(r, 1<<20))
		}
	}
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("X-Subrouter-User-Email", "Ann <Ann@Example.COM>")
	r.Header.Set("X-Subrouter-Model", " GPT-5.3-Codex-Spark ")
	if email, model := ExtractUserEmail(r), ExtractModel(r, 1<<20); email != "ann@example.com" || model != "GPT-5.3-Codex-Spark" {
		t.Errorf("a launcher's own headers say %q and %q", email, model)
	}
}

// A pin that nobody can read is refused. Taken for none, it would send the turn to any account.
func TestABadPinIsNoMissingPin(t *testing.T) {
	const one, other = "X-Subrouter-Account-ID", "X-Subrouter-Account"
	for name, c := range map[string]struct {
		header http.Header
		id     string
		bad    bool
	}{
		"none":              {http.Header{}, "", false},
		"one":               {http.Header{one: {" team-1 "}}, "team-1", false},
		"the other name":    {http.Header{other: {"team-2"}}, "team-2", false},
		"both agree":        {http.Header{one: {" team-1"}, other: {"team-1 "}}, "team-1", false},
		"empty":             {http.Header{one: {""}}, "", true},
		"blank":             {http.Header{other: {" \t "}}, "", true},
		"too long":          {http.Header{one: {strings.Repeat("a", 257)}}, "", true},
		"not printable":     {http.Header{other: {"team\x7f1"}}, "", true},
		"both and disagree": {http.Header{one: {"team-1"}, other: {"team-2"}}, "", true},
		"two of one":        {http.Header{http.CanonicalHeaderKey(one): {"team-1", "team-2"}}, "", true},
	} {
		id, there, err := ExtractAccountIDWithPresence(&http.Request{Header: c.header})
		if id != c.id || there != (len(c.header) > 0) || (err != nil) != c.bad {
			t.Errorf("%s: %q, there %t, %v", name, id, there, err)
		}
	}
}

func jsonRequest(wire []byte, encoding string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(wire))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Content-Encoding", encoding)
	return r
}

// Two machines, and two versions of the program, must read the same out of one body, or a chat has two names and two
// accounts. Codex packs its bodies: a service tier (PATCHES §27) that is not found there marks failures in the wrong
// pool. However often a body is asked, it goes out as it came.
func TestWhatABodySays(t *testing.T) {
	var pack bytes.Buffer
	packers := map[string]func() io.WriteCloser{
		"":     nil,
		"gzip": func() io.WriteCloser { return gzip.NewWriter(&pack) },
		"zstd": func() io.WriteCloser { w, _ := zstd.NewWriter(&pack); return w },
	}
	for _, c := range []struct{ body, id, model, tier string }{
		{`{"model":"gpt","input":[],"client_metadata":{"session_id":"s","thread_id":"t"}}`, "s", "gpt", ""}, // as Codex writes it
		{`{"a":{"session_id":"deep"},"session_id":"top","model":"m"}`, "top", "m", ""},
		{`{"input":[{"x":1},{"thread_id":" t2 "}]}`, "t2", "", ""},
		{`{"Session_ID":"up","MODEL":"no"}`, "up", "", ""},
		{`{"session\u005fid":"esc","m\u006fdel":"escm"}`, "esc", "escm", ""},
		{`{"request":{"model":"nested"}}`, "", "nested", ""},
		{`{"model":"  ","x":{"model":"inner"}}`, "", "", ""},
		{`{"model":{"model":"inner"}}`, "", "inner", ""},
		{`{"session_id":"  ","x":{"session_id":"n"}}`, "n", "", ""},
		{`{"session_id":123}`, "", "", ""},
		{`{"x":{"service_tier":"flex"},"service_tier" : "Priority"}`, "", "", "priority"},
		{`{"x":{"service_tier":"flex"}}`, "", "", ""},
		{`{"session_id":"first","session_id":"second","model":"a","model":{"x":1}}`, "first", "a", ""},
		{`{"n":1e400,"model":"big","session_id":"s"}`, "s", "big", ""},
		{`{"model":"gpt\"5é","conversation_id":"café-😀"}`, "café-😀", `gpt"5é`, ""},
		{`{"model":"` + strings.Repeat("m", 257) + `"}`, "", "", ""},
		{`[{"session_id":"arr","model":"am"}]`, "arr", "am", ""},
		{`{"model":"cut off",`, "", "cut off", ""},
		{`"{\"model\":\"x\"}"`, "", "", ""},
		{`null`, "", "", ""},
	} {
		for encoding, packer := range packers {
			wire := []byte(c.body)
			if pack.Reset(); packer != nil {
				w := packer()
				_, _ = w.Write(wire)
				_ = w.Close()
				wire = bytes.Clone(pack.Bytes())
			}
			r := jsonRequest(wire, encoding)
			for range 2 {
				id := ExtractID(r, 1<<20)
				if Unnamed(id) {
					id = ""
				}
				if model, tier := ExtractModel(r, 1<<20), ExtractServiceTier(r, 1<<20); id != c.id || model != c.model || tier != c.tier {
					t.Errorf("%s %s: chat %q, model %q, tier %q", encoding, c.body, id, model, tier)
				}
			}
			if sent, err := io.ReadAll(r.Body); err != nil || !bytes.Equal(sent, wire) {
				t.Errorf("%s %s: %d bytes go out for %d (%v)", encoding, c.body, len(sent), len(wire), err)
			}
		}
	}
	// One that is too large to be held whole names its model all the same, and goes out whole.
	large := fmt.Appendf(nil, `{"model":"gpt","input":%q}`, strings.Repeat("x", int(modelScanMaxBodyBytes)))
	r := jsonRequest(large, "")
	if model := ExtractModel(r, 1<<20); model != "gpt" {
		t.Errorf("a large body names %q", model)
	}
	if sent, err := io.ReadAll(r.Body); err != nil || !bytes.Equal(sent, large) {
		t.Errorf("of a large body %d bytes go out for %d (%v)", len(sent), len(large), err)
	}
}

// someJSON is a document that is made up, with keys and words that the walk has to look at twice.
func someJSON(rng *rand.Rand, depth int) string {
	pick := func(from ...string) string { return from[rng.Intn(len(from))] }
	kind := rng.Intn(3)
	if depth <= 0 || kind == 2 {
		return pick(`""`, `"  "`, `"a"`, `" b "`, `"c\"d"`, `"é"`, `"\u00e9"`, `"`+strings.Repeat("m", 257)+`"`, "1", "-2.5e3", "true", "false", "null", "0", "{}", "[]")
	}
	var inside []string
	for range rng.Intn(5) {
		value := someJSON(rng, depth-1)
		if kind == 0 {
			value = `"` + pick("model", "Model", "session_id", "SESSION_ID", "conversation_id", "Thread_Id", `m\u006fdel`, "input", "x", "service_tier", "ſession_id", "sessİon_id") + `": ` + value
		}
		inside = append(inside, value)
	}
	return []string{"{", "[ "}[kind] + strings.Join(inside, " ,\n") + []string{"}", "]"}[kind]
}

// The walk is our own, for speed. It takes whatever encoding/json takes, since a body that it refuses names no
// chat, and a document that is cut off anywhere does not break it.
func TestTheWalkRefusesNoJSON(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for range 20000 {
		body := []byte(someJSON(rng, 1+rng.Intn(5)))
		for _, data := range [][]byte{body, body[:rng.Intn(len(body)+1)]} {
			if _, ok := walkJSONFields(data, everyBodyField); !ok && json.Valid(data) {
				t.Fatalf("the walk refuses JSON: %q", data)
			}
		}
	}
}

// Claude Code names the model before the conversation. The answer must not cost a read of the conversation, which was
// 21% of a box's processor time (PATCHES §152): so what follows the model is not even JSON here. And nothing checks a
// body before the walk, which recurses: Go cannot recover from a stack overflow, so one request would end the daemon.
func TestABodyCostsNoMoreThanItsAnswer(t *testing.T) {
	if found, ok := walkJSONFields([]byte(`{"model":"claude-opus-5-5","messages":[not JSON`), bodyModel); !ok || found.model != "claude-opus-5-5" {
		t.Errorf("model %q, %t", found.model, ok)
	}
	for _, opening := range []string{"[", `{"a":`} {
		if found, ok := walkJSONFields([]byte(strings.Repeat(opening, 32<<20/len(opening))), bodyModel); ok || found.model != "" {
			t.Errorf("found %+v, %t in nothing but %q", found, ok, opening)
		}
	}
}

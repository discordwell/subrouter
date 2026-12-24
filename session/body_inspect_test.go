package session

import (
	"bytes"
	"encoding/json"
	"io"
	"math/rand"
	"strings"
	"testing"
)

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

// The walk takes whatever encoding/json takes, since a body that it refuses
// names no session, and a document cut off anywhere does not break it.
func TestTheWalkRefusesNoJSON(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for range 20000 {
		body := []byte(randomJSONValue(rng, 1+rng.Intn(5)))
		for _, data := range [][]byte{body, body[:rng.Intn(len(body)+1)]} {
			if _, ok := walkJSONFields(data, everyBodyField); !ok && json.Valid(data) {
				t.Fatalf("the walk refuses JSON: %q", data)
			}
		}
	}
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
// cost a read of the conversation, which was 21% of a box's processor time
// (PATCHES §152): so what follows the model is not even JSON here.
func TestTheModelIsFoundWithoutReadingTheConversation(t *testing.T) {
	found, ok := walkJSONFields([]byte(`{"model":"claude-opus-5-5","messages":[not JSON`), bodyModel)
	if !ok || found.model != "claude-opus-5-5" {
		t.Fatalf("model = %q, %t", found.model, ok)
	}
}

// A body too large to be held whole still names its model and goes out whole.
func TestExtractFallsBackPastInspectionBuffer(t *testing.T) {
	body := realisticCodexBody(int(modelScanMaxBodyBytes) + 1<<20)
	req := encodedJSONRequest(body, "")
	if got := ExtractModel(req, 1<<20); got != "gpt-5.3-codex" {
		t.Fatalf("ExtractModel = %q, want gpt-5.3-codex", got)
	}
	if forwarded, err := io.ReadAll(req.Body); err != nil || !bytes.Equal(forwarded, body) {
		t.Fatalf("forwarded %d bytes of %d, or others: %v", len(forwarded), len(body), err)
	}
}

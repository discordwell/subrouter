package session

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// codexResponsesBody mirrors the shape codex-cli sends to /v1/responses: the
// model first, the session id nested in client_metadata at the end.
const codexResponsesBody = `{"model":"gpt-5.3-codex","instructions":"be helpful","input":[],` +
	`"prompt_cache_key":"01a01336-3c47-7791-8883-ca794f5bd7c1",` +
	`"client_metadata":{"session_id":"01a01336-3c47-7791-8883-ca794f5bd7c1",` +
	`"thread_id":"01a01336-3c47-7791-8883-ca794f5bd7c1"}}`

func zstdBytes(t testing.TB, body string) []byte {
	t.Helper()
	var buf bytes.Buffer
	encoder, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatalf("new zstd writer: %v", err)
	}
	if _, err := encoder.Write([]byte(body)); err != nil {
		t.Fatalf("write zstd body: %v", err)
	}
	if err := encoder.Close(); err != nil {
		t.Fatalf("close zstd writer: %v", err)
	}
	return buf.Bytes()
}

func TestExtractIDUsesBareSessionIDHeader(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	req.Header.Set("session-id", "01a01336-3c47-7791-8883-ca794f5bd7c1")
	if got := ExtractID(req, 1<<20); got != "01a01336-3c47-7791-8883-ca794f5bd7c1" {
		t.Fatalf("ExtractID = %q, want the session-id header value", got)
	}
}

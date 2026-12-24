package session

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// The front sends the turns of a chat to one box. A key made for one request
// is no chat, and the body is not read there.
func TestExtractRoutingIDUsesHeadOnly(t *testing.T) {
	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"session_id":"body"}`))
	req.Header.Set("Idempotency-Key", "per-request")
	if got := ExtractRoutingID(req); got != "" {
		t.Fatalf("session = %q, want none", got)
	}
}

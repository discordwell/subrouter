package proxy

import (
	"io"
	"net/http"
)

// fablePoolRejected is Anthropic's refusal of an account whose week of Fable alone is spent.
func fablePoolRejected(w http.ResponseWriter) {
	w.Header().Set("anthropic-ratelimit-unified-status", "rejected")
	w.Header().Set("anthropic-ratelimit-unified-7d_oi-status", "rejected")
	w.Header().Set("anthropic-ratelimit-unified-5h-status", "allowed")
	w.Header().Set("anthropic-ratelimit-unified-7d-status", "allowed")
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"weekly fable limit"}}`)
}

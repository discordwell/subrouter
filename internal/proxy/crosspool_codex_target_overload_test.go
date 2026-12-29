package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// codexTargetedPost is a Codex turn that another daemon sends for one certain account here.
func codexTargetedPost(t *testing.T, server Server, target string) *http.Response {
	t.Helper()
	r, client := requestFromHere(http.MethodPost, "/responses", strings.NewReader(`{"model":"gpt-6-astra","session_id":"s1","input":[]}`)), httptest.NewRecorder()
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(remotePoolTargetAccountHeader, target)
	server.Handler().ServeHTTP(client, r)
	return client.Result()
}

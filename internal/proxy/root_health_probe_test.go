package proxy

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
)

// Health probes that agents send to the router root are answered here: before,
// chatgpt.com answered them with a Cloudflare 403 page on a pooled account
// (2026-10-14, #605). This daemon has no provider to forward them to. On the
// public listener the proxy handler runs on PublicHandler's credential-stripped
// copy of the server, whose own health would report a token-protected box as
// auth "open" with account import "disabled": both listeners must answer what
// /_subrouter/health does there, the configured daemon. They still take the
// proxy token first.
func TestRootHealthProbesDescribeTheConfiguredDaemon(t *testing.T) {
	server := Server{
		Sessions:           newSessionStore(t),
		AdminToken:         "admin-token",
		AccountImportToken: "import-token",
		LocalProxyToken:    "proxy-token",
		MaxBodyBytes:       1 << 20,
	}
	for name, listener := range map[string]http.Handler{"private": server.Handler(), "public": server.PublicHandler()} {
		get := func(path string, headers map[string]string) (int, map[string]any) {
			rec := roleRequest(listener, http.MethodGet, path, publicRemote, headers)
			var body map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			return rec.Code, body
		}
		status, want := get("/_subrouter/health", nil)
		if status != http.StatusOK || want["auth"] != "token" || want["account_import"] != AccountImportEnabled {
			t.Fatalf("%s /_subrouter/health = %d %v, want 200 describing a token-protected daemon", name, status, want)
		}
		for _, path := range []string{"/", "/health", "/healthz", "/v1/health", "/status"} {
			if status, got := get(path, bearer("proxy-token")); status != http.StatusOK || !reflect.DeepEqual(got, want) {
				t.Errorf("%s GET %s = %d %v\nwant what /_subrouter/health says there: %v", name, path, status, got, want)
			}
			if status, _ := get(path, nil); status == http.StatusOK {
				t.Errorf("%s GET %s without the proxy token = 200, want it refused", name, path)
			}
		}
	}
}

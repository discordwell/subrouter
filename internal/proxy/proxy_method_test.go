package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProxyMethodAllowedForForwardCompatibility(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions} {
		if !proxyMethodAllowed(method) {
			t.Fatalf("%s must remain forwardable", method)
		}
	}
	for _, method := range []string{http.MethodConnect, http.MethodTrace} {
		if proxyMethodAllowed(method) {
			t.Fatalf("%s must not be forwardable", method)
		}
	}
}

// deploy-box.sh and laptop-deploy-lib.sh ask for the provider route with TRACE,
// so that a deploy sends no provider anything. That rests on two things here:
// the proxy answers TRACE itself, before the token gate, and a path that nobody
// serves is a 404.
func TestADeployAsksForTheProviderRouteAndNoProvider(t *testing.T) {
	provider, upstream := newIdentityUpstream(t)
	server := identityServer(t, upstream, "", false, false)
	server.AllowLoopbackProxyWithoutToken = true
	server.LocalProxyToken = "proxy-token"
	ask := func(handler http.Handler, method string) int {
		t.Helper()
		listener := httptest.NewServer(handler)
		defer listener.Close()
		req, err := http.NewRequest(method, listener.URL+"/v1/messages", strings.NewReader(""))
		if err != nil {
			t.Fatal(err)
		}
		return identityDo(t, req).status
	}
	for name, handler := range map[string]http.Handler{"private": server.Handler(), "public": server.PublicHandler()} {
		if got := ask(handler, http.MethodTrace); got != http.StatusMethodNotAllowed {
			t.Errorf("TRACE /v1/messages on the %s listener = %d, want 405", name, got)
		}
	}
	if got := ask(http.NewServeMux(), http.MethodTrace); got != http.StatusNotFound {
		t.Errorf("TRACE on a mux without the route = %d, want 404", got)
	}
	if calls := provider.seen(); len(calls) != 0 {
		t.Fatalf("the provider was asked: %v", calls)
	}
	// What the scripts sent before: on a laptop, whose loopback needs no token,
	// it went through.
	if ask(server.Handler(), http.MethodPost); len(provider.seen()) == 0 {
		t.Fatal("a POST from loopback did not reach the provider, so this test would not notice one that does")
	}
}

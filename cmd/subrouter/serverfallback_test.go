package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func healthServer(t *testing.T, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_subrouter/health" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestHealthURLForStripsVersionSuffix(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"http://host:31415/v1", "http://host:31415/_subrouter/health"},
		{"http://host:31415", "http://host:31415/_subrouter/health"},
		{"https://subrouter.cmux.dev/v1/", "https://subrouter.cmux.dev/_subrouter/health"},
	} {
		got, err := healthURLFor(tc.in)
		if err != nil {
			t.Fatalf("healthURLFor(%q): %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("healthURLFor(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSameEndpointTreatsHTTPAndHTTPSAsDifferentOrigins(t *testing.T) {
	if sameEndpoint(
		"http://127.0.0.1:31415/v1",
		"https://127.0.0.1:31415/v1",
	) {
		t.Fatal("HTTP and HTTPS endpoints were treated as the same origin")
	}
}

func TestHealthURLForRejectsRelative(t *testing.T) {
	if _, err := healthURLFor("router-host:31415"); err == nil {
		t.Fatal("expected error for non-absolute base URL")
	}
	if _, err := healthURLFor("   "); err == nil {
		t.Fatal("expected error for empty base URL")
	}
}

func TestServerHealthy(t *testing.T) {
	ok := healthServer(t, http.StatusOK)
	if !serverHealthy(context.Background(), fallbackHTTPClient(), ok.URL+"/v1") {
		t.Fatal("healthy server reported unhealthy")
	}

	bad := healthServer(t, http.StatusInternalServerError)
	if serverHealthy(context.Background(), fallbackHTTPClient(), bad.URL+"/v1") {
		t.Fatal("500 reported healthy")
	}

	// A closed listener stands in for an unreachable host.
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	if serverHealthy(context.Background(), fallbackHTTPClient(), deadURL+"/v1") {
		t.Fatal("closed server reported healthy")
	}
}

func TestEnsureLocalHealthyStartsDeadDaemon(t *testing.T) {
	// The daemon is "started" by flipping the handler to healthy.
	var healthy atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	started := 0
	start := func() error { started++; healthy.Store(true); return nil }

	var warn bytes.Buffer
	if !ensureLocalHealthy(context.Background(), fallbackHTTPClient(), srv.URL+"/v1", start, &warn) {
		t.Fatal("expected daemon to become healthy after autostart")
	}
	if started != 1 {
		t.Fatalf("start called %d times, want 1", started)
	}
	if !strings.Contains(warn.String(), "starting it") {
		t.Fatalf("expected an autostart notice, got %q", warn.String())
	}
}

func TestEnsureLocalHealthySkipsStartWhenAlreadyUp(t *testing.T) {
	local := healthServer(t, http.StatusOK)
	started := 0
	start := func() error { started++; return nil }

	if !ensureLocalHealthy(context.Background(), fallbackHTTPClient(), local.URL+"/v1", start, nil) {
		t.Fatal("healthy daemon reported unhealthy")
	}
	if started != 0 {
		t.Fatalf("start called %d times on a healthy daemon, want 0", started)
	}
}

func TestEnsureLocalHealthyReportsStartFailure(t *testing.T) {
	dead := healthServer(t, http.StatusServiceUnavailable)
	start := func() error { return errors.New("launchctl exploded") }

	var warn bytes.Buffer
	if ensureLocalHealthy(context.Background(), fallbackHTTPClient(), dead.URL+"/v1", start, &warn) {
		t.Fatal("expected failure when the starter errors")
	}
	if !strings.Contains(warn.String(), "launchctl exploded") {
		t.Fatalf("expected the start error surfaced, got %q", warn.String())
	}
}

// Upstream (f39439a) narrowed the predicate to bare and `proxy`; this fork keeps
// every launching form on it, because srRunner.claude gates the PATCHES 15
// local-first spill and the PATCHES 16 peer fall-through on it.
func TestClaudeLaunchesAgent(t *testing.T) {
	for _, args := range [][]string{
		nil, {}, {"run"}, {"run", "work"}, {"--model", "opus"}, {"-p", "hi"}, {"work", "-p", "hi"},
		{"proxy"}, {"proxy", "--resume", "session-a"},
	} {
		if !claudeLaunchesAgent(args) {
			t.Errorf("claudeLaunchesAgent(%v) = false, want true", args)
		}
	}
	for _, args := range [][]string{
		{"list"}, {"ls"}, {"status"}, {"add"}, {"login"}, {"push"}, {"upload"}, {"switch"}, {"use"},
		{"remove"}, {"rm"}, {"env"}, {"pick"}, {"proxy-scope"}, {"help"}, {"-h"}, {"--help"},
	} {
		if claudeLaunchesAgent(args) {
			t.Errorf("claudeLaunchesAgent(%v) = true, want false", args)
		}
	}
}

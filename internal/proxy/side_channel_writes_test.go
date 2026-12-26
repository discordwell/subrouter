package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
)

// The paths below are the ones a side request can take besides "served on
// the pin" and "no pin": an evicted pin, a forced account, a changed user
// email, a machine policy, and the transient-refresh one-turn peer forward.
// Every one of them used to write placement (a pin, a binding or a peer hold)
// on a model turn's behalf; each test here goes red if its guard is dropped.

func sendSideWithHeaders(t *testing.T, handler http.Handler, path string, headers map[string]string, body string) *http.Response {
	t.Helper()
	front := httptest.NewServer(handler)
	t.Cleanup(front.Close)
	req, err := http.NewRequest(http.MethodPost, front.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	response.Body.Close()
	return response
}

func codexAnalyticsHeaders(windowID string, extra map[string]string) map[string]string {
	headers := map[string]string{"X-Subrouter-Agent": "codex", "X-Codex-Window-ID": windowID}
	for key, value := range extra {
		headers[key] = value
	}
	return headers
}

// Machine bindings record real usage. A side request on a conversation no
// model turn has placed yet is served on a pick and binds no machine; a model
// turn in the same fixture does bind (the calibration that the check can see
// a binding at all).
func TestSideRequestBindsNoMachine(t *testing.T) {
	bindings := func(server Server) int {
		return len(server.MachinePolicy.Bindings(accounts.ProviderCodex, "hot")) +
			len(server.MachinePolicy.Bindings(accounts.ProviderCodex, "cool"))
	}

	calibration, _, _, _ := coldCodexSideFixture(t, nil)
	calibration.MachinePolicy = NewMachinePolicy(t.TempDir(), MachinePolicyObserve, true)
	const modelThread = "019a4d2e-0000-7000-8000-00000000000a"
	sendSideWithHeaders(t, calibration.Handler(), "/v1/responses", codexAnalyticsHeaders(modelThread+":0", nil), `{}`)
	if bindings(calibration) == 0 {
		t.Fatal("calibration: a model turn bound no machine; this test cannot see a binding")
	}

	server, store, rec, _ := coldCodexSideFixture(t, nil)
	server.MachinePolicy = NewMachinePolicy(t.TempDir(), MachinePolicyObserve, true)
	const sideOnlyThread = "019a4d2e-0000-7000-8000-000000000009"
	response := sendSideWithHeaders(t, server.Handler(), codexAnalyticsPath, codexAnalyticsHeaders(sideOnlyThread+":0", nil), `{"events":[]}`)
	if response.StatusCode != http.StatusOK || len(rec.served()) != 1 {
		t.Fatalf("status %d, local %d: want the side request served once", response.StatusCode, len(rec.served()))
	}
	if n := bindings(server); n != 0 {
		t.Fatalf("a side request bound %d machine(s)", n)
	}
	if _, ok := store.Get("codex", sideOnlyThread); ok {
		t.Fatal("a side request pinned a conversation no model turn has placed")
	}
}

// claudeSidePeer answers every forwarded request with status (200 naming its
// account when zero) and records whether the session was already held when
// each request arrived.
type claudeSidePeer struct {
	hits          atomic.Int32
	heldAtArrival atomic.Bool
}

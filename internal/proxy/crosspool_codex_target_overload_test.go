package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// P8 on the box half, for Codex: a TARGETED Codex turn (PATCHES §31) is a hard
// placement, so every stage that could substitute an account is disarmed --
// but a provider-side 5xx or capacity answer is not the account's, and must
// neither end the decider's hold nor reach the decider as the box's "my pool
// is spent". Before this, the Codex capacity layer (§27's stay ladder) was not
// installed on a targeted turn at all and the stamp named overload for Claude
// only, so ONE upstream 503 reached the decider bare, classifyAccountSwitch
// read it as a legacy peer's peer_declined (forced), and the hold ended, the
// peer went down for the turn, and the session was re-ranked.

func codexTargetedPost(t *testing.T, server Server, target string) *http.Response {
	t.Helper()
	proxy := httptest.NewServer(server.Handler())
	t.Cleanup(proxy.Close)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, proxy.URL+"/responses",
		strings.NewReader(`{"model":"gpt-6-astra","session_id":"s1","input":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(remotePoolTargetAccountHeader, target)
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { response.Body.Close() })
	return response
}

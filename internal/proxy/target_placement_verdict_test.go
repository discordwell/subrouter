package proxy

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// What a box tells the one that sent it a turn for an account, by what the provider answered. "Refused" moves the chat for good, and
// "transient" keeps it, so a spent limit, a login that ended and a model that the plan has not are the one, and a burst or a provider
// at capacity the other. The body is looked into for that, and goes on to the last byte.
func TestStampTargetedResponse(t *testing.T) {
	codex := accounts.Account{ID: "cx", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth}
	server := Server{SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
		{AccountID: "cx", Provider: accounts.ProviderCodex, Fresh: true, Headroom: 0.6, ShortHeadroom: 0.6},
	}))}
	for _, tc := range []struct {
		name, body                 string
		status                     int
		wantRefused, wantTransient string
	}{
		{name: "usage limit reached", status: http.StatusTooManyRequests, wantRefused: selectacct.VerdictExhausted,
			body: `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`},
		{name: "headerless burst 429", status: http.StatusTooManyRequests, body: `{"error":{"type":"rate_limit"}}`, wantTransient: "1"},
		{name: "dead credential", status: http.StatusUnauthorized, body: `{}`, wantRefused: targetRefusedAuthInvalid},
		{name: "model not in the plan", status: http.StatusBadRequest, wantRefused: targetRefusedModelUnsupported,
			body: `{"error":{"type":"invalid_request_error","message":"The 'gpt-5.6-sol' model is not supported when using Codex with a ChatGPT account."}}`},
		{name: "503", status: http.StatusServiceUnavailable, body: `{"error":"unavailable"}`, wantTransient: remotePoolTransientOverload},
		{name: "429 that names capacity", status: http.StatusTooManyRequests, wantTransient: remotePoolTransientOverload,
			body: `{"error":{"code":"server_is_overloaded","message":"Selected model is at capacity"}}`},
		{name: "served", status: http.StatusOK, body: `{"id":"r"}`},
		{name: "client error", status: http.StatusBadRequest, body: `{"error":"bad"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := &http.Response{StatusCode: tc.status, Header: http.Header{},
				Body: io.NopCloser(strings.NewReader(tc.body))}
			server.stampTargetedResponse(response, codex, "")
			if got := response.Header.Get(remotePoolTargetRefusedHeader); got != tc.wantRefused {
				t.Fatalf("refused = %q, want %q", got, tc.wantRefused)
			}
			if got := response.Header.Get(remotePoolTransientHeader); got != tc.wantTransient {
				t.Fatalf("transient = %q, want %q", got, tc.wantTransient)
			}
			if body, _ := io.ReadAll(response.Body); string(body) != tc.body {
				t.Fatalf("body after the stamp = %q, want it intact: %q", body, tc.body)
			}
		})
	}
}

package proxy

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// The layers of a turn draw on one count of tries, so that they cannot multiply:
// tries after an overload or without sealed reasoning count for the replay too.
func TestTheLayersOfATurnShareOneCountOfTries(t *testing.T) {
	for _, row := range []struct {
		provider accounts.Provider
		body     string
		answers  []int // over and over
		refusal  string
	}{
		{accounts.ProviderClaude, `{"model":"claude","messages":[]}`, []int{500, 500, 408}, `{"error":{"type":"overloaded_error"}}`},
		{accounts.ProviderCodex, `{"model":"gpt-5.6-codex","input":[{"type":"reasoning","id":"rs_1","encrypted_content":"sealed","summary":[]}]}`,
			[]int{400, 408}, `{"error":{"code":"invalid_encrypted_content","message":"The encrypted content could not be verified."}}`},
	} {
		budget, calls := newAttemptBudget(2), 0
		inner := usageLimitRetryTransport{
			base: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: row.answers[(calls-1)%len(row.answers)], Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(row.refusal)), Request: request}, nil
			}),
			provider: row.provider, maxAttempts: replayablePostMaxAttempts, budget: budget,
			sleep: func(context.Context, time.Duration) error { return nil },
		}
		response, err := replayablePostRetryTransport{base: inner, budget: budget}.RoundTrip(retryBudgetRequest(t, []byte(row.body)))
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if calls != 3 {
			t.Errorf("%s: %d sends with two tries more, want 3", row.provider, calls)
		}
	}
}

func retryBudgetRequest(t *testing.T, body []byte) *http.Request {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "https://upstream.invalid/responses", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	request.ContentLength = int64(len(body))
	return request
}

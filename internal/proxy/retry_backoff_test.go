package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSleepForRetryWaitsThenReportsTrue(t *testing.T) {
	start := time.Now()
	if !sleepForRetry(context.Background(), 40*time.Millisecond) {
		t.Fatal("sleepForRetry reported the caller gave up, want true")
	}
	if elapsed := time.Since(start); elapsed < 30*time.Millisecond {
		t.Fatalf("returned after %s, want it to actually wait ~40ms", elapsed)
	}
}

// A client that has already hung up must not be kept waiting through the
// remaining backoff.
func TestSleepForRetryAbortsWhenClientGivesUp(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	if sleepForRetry(ctx, 5*time.Second) {
		t.Fatal("sleepForRetry waited out a canceled context, want an immediate abort")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("took %s to notice cancellation, want near-immediate", elapsed)
	}
}

type alwaysResetTransport struct{ attempts int }

func (t *alwaysResetTransport) RoundTrip(_ *http.Request) (*http.Response, error) {
	t.attempts++
	return nil, errors.New("write tcp4 10.0.0.1:1->10.0.0.2:443: use of closed network connection")
}

// The whole point of the retry budget is to span a brief upstream refusal.
// Firing every attempt in the same microsecond spends it for nothing, which is
// how six retries still produced a 502.
func TestReplayablePostRetrySpacesOutAttempts(t *testing.T) {
	t.Parallel()
	base := &alwaysResetTransport{}
	transport := replayablePostRetryTransport{
		base:        base,
		maxAttempts: 4,
		method:      http.MethodPost,
		path:        "/responses",
	}

	request, err := http.NewRequest(http.MethodPost, "https://example.invalid/responses", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	request.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("{}")), nil
	}

	start := time.Now()
	if _, err := transport.RoundTrip(request); err == nil {
		t.Fatal("expected the retryable transport error to surface after the budget is spent")
	}
	elapsed := time.Since(start)

	if base.attempts != 4 {
		t.Fatalf("made %d attempts, want 4", base.attempts)
	}
	// Three gaps between four attempts.
	var want time.Duration
	for attempt := 1; attempt <= 3; attempt++ {
		want += retryBackoff(attempt)
	}
	if elapsed < want {
		t.Fatalf("four attempts took %s, want at least %s of backoff between them; retries are firing back to back", elapsed, want)
	}
}

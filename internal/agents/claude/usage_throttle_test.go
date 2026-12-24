package claude

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

type usage429Transport func(*http.Request) (*http.Response, error)

func (f usage429Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestUsageThrottleDeadlineFromProviderHeaders(t *testing.T) {
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	for raw, want := range map[string]time.Duration{"1800": 30 * time.Minute, now.Add(time.Hour).Format(http.TimeFormat): time.Hour} {
		if got := usageThrottleRetryAt(raw, now).Sub(now); got != want {
			t.Errorf("Retry-After %q: asked again after %s, want %s", raw, got, want)
		}
	}
	for _, raw := range []string{"0", "", "oops"} {
		if !usageThrottleRetryAt(raw, now).After(now) {
			t.Errorf("Retry-After %q: a throttled endpoint is asked again at once", raw)
		}
	}
}

func TestFetchUsageKeepsQuotaWindowsFromThrottledResponse(t *testing.T) {
	reset := time.Now().Add(2 * time.Hour).Unix()
	client := &http.Client{Transport: usage429Transport(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Status:     "429 Too Many Requests",
			Header: http.Header{
				"Retry-After":                                []string{"60"},
				"Anthropic-Ratelimit-Unified-5h-Status":      []string{"allowed"},
				"Anthropic-Ratelimit-Unified-5h-Utilization": []string{"0.42"},
				"Anthropic-Ratelimit-Unified-5h-Reset":       []string{strconv.FormatInt(reset, 10)},
			},
			Body: io.NopCloser(strings.NewReader("{}")),
		}, nil
	})}
	_, err := FetchUsage(context.Background(), client, "fake-credential")
	var throttled *UsageThrottleError
	if !errors.As(err, &throttled) || len(throttled.Windows) != 1 {
		t.Fatalf("error = %#v, want one reset window", err)
	}
	if throttled.Windows[0].UsedPercent != 42 || throttled.Windows[0].ResetAt.IsZero() {
		t.Fatalf("windows = %+v, want utilization and reset", throttled.Windows)
	}
}

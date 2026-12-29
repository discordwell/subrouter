package claude

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type usage429Transport func(*http.Request) (*http.Response, error)

func (f usage429Transport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// A usage page that puts us off is asked again when it said, in either form of the header, and never at once. The limits that
// stand in its headers count.
func TestAUsagePageThatPutsUsOff(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	for after, want := range map[string]time.Duration{"1800": 30 * time.Minute, now.Add(time.Hour).UTC().Format(http.TimeFormat): time.Hour, "0": 0, "": 0, "oops": 0} {
		client := &http.Client{Transport: usage429Transport(func(r *http.Request) (*http.Response, error) {
			header := http.Header{}
			for name, value := range map[string]string{"Retry-After": after, "Anthropic-Ratelimit-Unified-5h-Status": "allowed",
				"Anthropic-Ratelimit-Unified-5h-Utilization": "0.42", "Anthropic-Ratelimit-Unified-5h-Reset": "1790812800"} {
				header.Set(name, value)
			}
			return &http.Response{StatusCode: http.StatusTooManyRequests, Header: header, Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
		})}
		_, err := FetchUsage(context.Background(), client, "fake-credential")
		var off *UsageThrottleError
		if !errors.As(err, &off) || len(off.Windows) != 1 || off.Windows[0].UsedPercent != 42 || off.Windows[0].ResetAt.Unix() != 1790812800 {
			t.Fatalf("Retry-After %q: %#v, want the limit of five hours", after, err)
		}
		if waits := off.RetryAt.Sub(now); waits < 10*time.Second || want > 0 && (waits < want || waits > want+time.Minute) {
			t.Errorf("Retry-After %q: asked again after %s, want %s", after, waits, want)
		}
	}
}

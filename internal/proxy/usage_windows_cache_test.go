package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

type countingTransport struct {
	calls     int
	responses func() *http.Response
}

type invalidationRaceTransport struct {
	firstStarted  chan struct{}
	releaseFirst  chan struct{}
	secondStarted chan struct{}
	mu            sync.Mutex
	calls         int
}

func (t *invalidationRaceTransport) RoundTrip(*http.Request) (*http.Response, error) {
	t.mu.Lock()
	t.calls++
	call := t.calls
	t.mu.Unlock()
	if call == 1 {
		close(t.firstStarted)
		<-t.releaseFirst
		return codexUsageResponseForTest(10), nil
	}
	close(t.secondStarted)
	return codexUsageResponseForTest(20), nil
}

func codexUsageResponseForTest(usedPercent float64) *http.Response {
	body := fmt.Sprintf(`{"rate_limit":{"primary_window":{"used_percent":%.1f,"limit_window_seconds":18000}}}`, usedPercent)
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

func (c *countingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.calls++
	return c.responses(), nil
}

func claudeUsageOK() *http.Response {
	body := `{"five_hour":{"utilization":40.0,"resets_at":"2030-01-01T00:00:00+00:00"},"seven_day":{"utilization":10.0,"resets_at":"2030-01-02T00:00:00+00:00"}}`
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

func claudeUsage429() *http.Response {
	return &http.Response{StatusCode: http.StatusTooManyRequests, Status: "429 Too Many Requests", Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}}
}

// What a read from before a claim says comes after the claim, and must not stand. The next one
// waits until it is over, since a provider is asked for a page once at a time.
func TestAForgottenReadingDoesNotComeBack(t *testing.T) {
	transport := &invalidationRaceTransport{
		firstStarted:  make(chan struct{}),
		releaseFirst:  make(chan struct{}),
		secondStarted: make(chan struct{}),
	}
	ref := &AccountRef{}
	client := &http.Client{Transport: transport}
	account := accounts.Account{ID: "codex@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "tok"}
	type result struct {
		windows []accounts.UsageWindow
		err     error
	}
	firstResult := make(chan result, 1)
	go func() {
		windows, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account)
		firstResult <- result{windows: windows, err: err}
	}()
	<-transport.firstStarted

	ref.forgetUsageWindows(account)
	secondResult := make(chan result, 1)
	go func() {
		windows, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account)
		secondResult <- result{windows: windows, err: err}
	}()
	select {
	case <-transport.secondStarted:
		t.Error("the page is asked for while it is under way")
	case <-time.After(50 * time.Millisecond):
	}
	close(transport.releaseFirst)
	first, second := <-firstResult, <-secondResult
	if first.err != nil || second.err != nil {
		t.Fatalf("fetch errors: first=%v second=%v", first.err, second.err)
	}
	if len(first.windows) != 1 || first.windows[0].UsedPercent != 10 {
		t.Fatalf("first result = %+v, want old 10%% observation", first.windows)
	}
	if len(second.windows) != 1 || second.windows[0].UsedPercent != 20 {
		t.Fatalf("refreshed result = %+v, want 20%% observation", second.windows)
	}
	ref.usageWindowsMu.Lock()
	entry := ref.usageWindows[account.ID+"\x00"+string(account.Provider)]
	ref.usageWindowsMu.Unlock()
	if len(entry.windows) != 1 || entry.windows[0].UsedPercent != 20 {
		t.Fatalf("cache after old flight = %+v, want refreshed 20%% observation", entry.windows)
	}
}

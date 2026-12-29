package proxy

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// An account whose usage page says to come again later is not asked before that, and its row goes by what is known: the last
// reading, or the figures that the refusal carried, neither of them as fresh. A login that is refused is no such pause.
func TestAThrottledUsagePageIsLeftAlone(t *testing.T) {
	busy := func() *http.Response {
		return &http.Response{StatusCode: http.StatusTooManyRequests, Status: "429 Too Many Requests", Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{
			"Retry-After": {"1800"}, "Anthropic-Ratelimit-Unified-5h-Status": {"allowed"}, "Anthropic-Ratelimit-Unified-5h-Utilization": {"0.42"},
			"Anthropic-Ratelimit-Unified-5h-Reset": {strconv.FormatInt(time.Now().Add(2*time.Hour).Unix(), 10)}}}
	}
	refused := func() *http.Response {
		return &http.Response{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized", Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}
	}
	for name, c := range map[string]struct {
		known   bool // it was read before
		answers func() *http.Response
		figures bool
		again   bool // it is asked at each look
	}{
		"busy":                            {false, busy, true, false},
		"busy, and it was read before":    {true, busy, true, false},
		"busy without a figure, and read": {true, claudeUsage429, true, false},
		"refused":                         {false, refused, false, true},
	} {
		page, ref := &countingTransport{responses: claudeUsageOK}, &AccountRef{}
		client, account := &http.Client{Transport: page}, accounts.Account{ID: "a", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "a"}
		if c.known {
			ref.readUsageWindowsCached(t.Context(), client, account)
			pageAges(ref)
		}
		page.responses = c.answers
		asked := page.calls
		for look := range 3 {
			was := page.calls
			got := ref.readUsageWindowsCached(t.Context(), client, account)
			if got.fresh || (len(got.windows) > 0) != c.figures || (got.err == nil) != c.figures || c.figures && got.measuredAt.IsZero() || look > 0 && got.throttled == c.again {
				t.Errorf("%s, look %d: %+v, want figures: %v, and none fresh", name, look+1, got, c.figures)
			}
			if look > 0 && (page.calls > was) != c.again {
				t.Errorf("%s: at look %d the page was asked %d times, and %d at first", name, look+1, page.calls-was, was-asked)
			}
		}
	}
}

package proxy

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

const replayablePostMaxBodyBytes = 128 << 20
const replayablePostMaxAttempts = 6

const subrouterNoRetryHeader = "X-Subrouter-No-Retry"

func subrouterNoRetryRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(r.Header.Get(subrouterNoRetryHeader))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

func (s Server) usageLimitRetryMaxAttempts(ctx context.Context, provider accounts.Provider) int {
	// Claude quota 429s are fast account switches, so walk the local pool once
	// before giving up. Other providers retain the bounded request-wide retry
	// count and their existing backoff behavior.
	if provider == accounts.ProviderClaude {
		if poolSize := len(filterAccountsForProvider(s.accountListContext(ctx), provider)); poolSize > 0 {
			return poolSize
		}
	}
	return replayablePostMaxAttempts
}

func retryableResponsesPostRequest(r *http.Request) bool {
	if r == nil || r.Method != http.MethodPost {
		return false
	}
	path := r.URL.Path
	return path == "/responses" ||
		path == "/v1/responses" ||
		// A chatgpt_base_url client's /backend-api/codex/responses, after
		// pathForUpstream strips /backend-api for an OAuth account.
		path == "/codex/responses" ||
		path == "/responses/compact" ||
		path == "/v1/responses/compact" ||
		// Codex's web-search backend. The body carries a query, so replaying it
		// is as safe as replaying a GET; without it every transport-level blip
		// (TLS record failure, port exhaustion, broken pipe) reached the client
		// as a 502 that the retry layer already absorbs for /responses.
		path == "/alpha/search" ||
		path == "/v1/alpha/search"
}

func retryableUpstreamPostRequest(provider accounts.Provider, r *http.Request) bool {
	if provider == accounts.ProviderClaude {
		if r == nil || r.Method != http.MethodPost {
			return false
		}
		return claudeMessagesPath(r.URL.Path)
	}
	if _, keyed := keyedProviderFor(provider); keyed {
		if r == nil || r.Method != http.MethodPost {
			return false
		}
		switch r.URL.Path {
		case "/chat/completions", "/v1/chat/completions", "/messages", "/v1/messages", "/responses", "/v1/responses":
			return true
		default:
			return false
		}
	}
	return retryableResponsesPostRequest(r)
}

// makeRequestBodyReplayable reports false for a body too large to keep.
func makeRequestBodyReplayable(r *http.Request) (bool, error) {
	if r.Body == nil || r.GetBody != nil {
		return true, nil
	}
	_, err := keepBody(r)
	if errors.Is(err, errBodyTooLarge) {
		return false, nil
	}
	return err == nil, err
}

type prefixReadCloser struct {
	io.Reader
	io.Closer
}

type replayablePostRetryTransport struct {
	base        http.RoundTripper
	logger      *slog.Logger
	agent       string
	session     string
	account     string
	method      string
	path        string
	upstream    string
	maxAttempts int
	// budget is the retry allowance when the layer is used standalone; in the
	// request stack the attempt state carries the shared one. Nil is reserved
	// for standalone/unbounded use.
	budget *attemptBudget
	// attempt is the request's shared state, set by upstreamLayers.build. Nil
	// when the layer is constructed on its own.
	attempt *upstreamAttempt
}

func (t replayablePostRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	maxAttempts := t.maxAttempts
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	a := t.attempt
	if a == nil {
		a = standaloneUpstreamAttempt(req, nil, accounts.Account{ID: t.account}, t.budget)
	}
	// Every replay re-sends this layer's input, so it goes to the account the
	// input is addressed to, even after a layer below moved elsewhere.
	addressed := a.current()
	attemptReq := req
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		trace := newUploadAttemptTrace(attemptReq.ContentLength)
		response, err := a.send(t.base, trace.attach(attemptReq), addressed)
		retryStatus := err == nil && retryablePostUpstreamStatus(response)
		retryTransportErr := err != nil && retryablePostTransportError(err)
		if (!retryStatus && !retryTransportErr) || !a.replayable() || req.Context().Err() != nil || attempt == maxAttempts || !a.consume() {
			// The last attempt's failure is what the client sees as a 502, so
			// record how the transport got there before giving up.
			if err != nil && t.logger != nil {
				t.logger.Log(context.Background(), requestFailureLevel(req.Context(), err), "replayable upstream request exhausted",
					append([]any{"agent", t.agent, "session", t.session, "account", t.account,
						"method", t.method, "path", t.path, "upstream", t.upstream,
						"attempts", attempt, "max_attempts", maxAttempts, "error", err},
						trace.attrs()...)...)
			}
			return response, tagRoutedAttemptError(err, attemptReq, a.current())
		}
		nextReq, replayErr := a.replay(req, nil)
		if replayErr != nil {
			return response, err
		}
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		// Deliberately do NOT call CloseIdleConnections here.
		//
		// It used to run on every retry, to avoid handing the next attempt
		// another connection the peer had already closed. But t.base is the one
		// transport shared by every session, so a single retry discarded the
		// entire pool for every host and every caller. Under failure that is a
		// feedback loop: failures cause retries, retries empty the pool, every
		// subsequent request has to dial, the extra dials exhaust the machine's
		// ephemeral ports, and the resulting dial failures cause more retries.
		// That is how a Mac mini worker ran out of ports a second time, with
		// 33k sockets in TIME_WAIT against a 32k range.
		//
		// The staleness this guarded against is now prevented at the source:
		// IdleConnTimeout is held below the upstream's measured 15s idle close,
		// so a pooled connection is dropped by us before the peer drops it. Go's
		// transport also retires the specific connection that just errored, so
		// the next attempt will not reuse it.
		attemptReq = nextReq
		if t.logger != nil {
			if retryStatus {
				t.logger.Warn("retrying replayable upstream request after upstream timeout status", "agent", t.agent, "session", t.session, "account", t.account, "method", t.method, "path", t.path, "upstream", t.upstream, "attempt", attempt+1, "max_attempts", maxAttempts, "status", response.StatusCode, "cf_ray", response.Header.Get("Cf-Ray"), "request_id", response.Header.Get("X-Request-ID"))
			} else {
				t.logger.Warn("retrying replayable upstream request after transport failure",
					append([]any{"agent", t.agent, "session", t.session, "account", t.account,
						"method", t.method, "path", t.path, "upstream", t.upstream,
						"attempt", attempt + 1, "max_attempts", maxAttempts, "error", err},
						trace.attrs()...)...)
			}
		}
		if !sleepForRetry(req.Context(), retryBackoff(attempt)) {
			return response, err
		}
	}
	return a.send(t.base, req, addressed)
}

// retryBackoff returns how long to wait before the attempt after n.
//
// Retries used to fire back to back, so all six attempts completed within
// microseconds. That is the worst possible strategy against an upstream that is
// briefly refusing connections: the whole retry budget burns before the far end
// recovers, and the client gets a 502. Backing off gives it time to come back,
// while the cap keeps the added latency bounded on a genuinely dead upstream.
func retryBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	backoff := retryBaseBackoff << (attempt - 1)
	if backoff > retryMaxBackoff {
		backoff = retryMaxBackoff
	}
	return backoff
}

const (
	retryBaseBackoff = 100 * time.Millisecond
	// Bounds the worst case: with six attempts the added latency stays near a
	// couple of seconds, far better than surfacing a 502 to the caller.
	retryMaxBackoff = 800 * time.Millisecond
)

// sleepForRetry waits for the backoff, reporting false if the caller gave up
// first so a client that has already hung up is not kept waiting.
func sleepForRetry(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func retryablePostUpstreamStatus(response *http.Response) bool {
	return response != nil && response.StatusCode == http.StatusRequestTimeout
}

func retryablePostTransportError(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	return strings.Contains(message, "broken pipe") ||
		strings.Contains(message, "use of closed network connection") ||
		strings.Contains(message, "tls: bad record MAC") ||
		strings.Contains(message, "connection reset by peer") ||
		strings.Contains(message, "unexpected EOF")
}

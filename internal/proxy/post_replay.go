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
	"github.com/discordwell/subrouter/internal/relay"
)

const replayablePostMaxBodyBytes = 128 << 20

// replayablePostMaxAttempts bounds the sends of one turn over all layers, but for
// a used-up Claude account, whose turn may ask the whole pool.
const replayablePostMaxAttempts = 6

const subrouterNoRetryHeader = relay.NoRetryHeader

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
	if isKeyedProvider(provider) {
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

// replayablePostRetryTransport sends a turn a second time, at once, when its
// connection broke under it or the provider says that it did not get all of it (408).
// Whatever stands above this layer costs more: the front waits, a region or Azure
// moves the chat.
type replayablePostRetryTransport struct {
	base     http.RoundTripper
	logger   *slog.Logger
	agent    string
	session  string
	account  string
	method   string
	path     string
	upstream string
	// budget is the retry allowance when the layer is used standalone; in the
	// request stack the attempt state carries the shared one. Nil is reserved
	// for standalone/unbounded use.
	budget *attemptBudget
	// attempt is the request's shared state, set by upstreamLayers.build. Nil
	// when the layer is constructed on its own.
	attempt *upstreamAttempt
}

// replayPause lets a connection pool that has just lost a connection notice others.
const replayPause = 100 * time.Millisecond

func (t replayablePostRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	a := t.attempt
	if a == nil {
		a = standaloneUpstreamAttempt(req, nil, accounts.Account{ID: t.account}, t.budget)
	}
	// The replay re-sends this layer's input, so it goes to the account the
	// input is addressed to, even after a layer below moved elsewhere.
	addressed := a.current()
	attemptReq := req
	for again := false; ; again = true {
		trace := newUploadAttemptTrace(attemptReq.ContentLength)
		log := func(message string, response *http.Response, err error) {
			fields := []any{"agent", t.agent, "session", t.session, "account", t.account,
				"method", t.method, "path", t.path, "upstream", t.upstream}
			if err != nil {
				fields = append(append(fields, "error", err), trace.attrs()...)
			} else {
				fields = append(fields, "status", response.StatusCode, "cf_ray", response.Header.Get("Cf-Ray"), "request_id", response.Header.Get("X-Request-ID"))
			}
			t.logger.Warn(message, fields...)
		}
		response, err := a.send(t.base, trace.attach(attemptReq), addressed)
		if again || !brokeUnderTheTurn(response, err) || !a.replayable() || req.Context().Err() != nil || !a.consume() {
			// The last attempt's failure is what the client sees as a 502, so
			// record how the transport got there before giving up.
			if err != nil && t.logger != nil && !endedByClient(req.Context(), err) {
				log("replayable upstream request exhausted", nil, err)
			}
			return response, tagRoutedAttemptError(err, a.current())
		}
		nextReq, replayErr := a.replay(req, nil)
		if replayErr != nil {
			return response, err
		}
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		if t.logger != nil {
			log("the connection to the provider broke under a turn; it goes out again", response, err)
		}
		// No CloseIdleConnections: every session shares the transport, and each
		// would have to dial anew. Under failure that used up a machine's ports.
		if !sleepUnlessDone(req.Context(), replayPause) {
			return response, err
		}
		attemptReq = nextReq
	}
}

// brokeUnderTheTurn reports a connection that broke after the turn went out. One
// that never left waits for the front: the network is down.
func brokeUnderTheTurn(response *http.Response, err error) bool {
	if err == nil {
		return response != nil && response.StatusCode == http.StatusRequestTimeout
	}
	_, neverSent, transient := transientNetworkCause(err)
	return transient && !neverSent
}

// sleepUnlessDone waits d before the next try, returning false if the request ended first.
func sleepUnlessDone(ctx context.Context, d time.Duration) bool {
	progressOf(ctx).at(phaseHeld, "")
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

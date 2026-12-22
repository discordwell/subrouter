package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// DefaultClientRetryAfterMax is serve's ClientRetryAfterMax (PATCHES §78). A
// Claude Code session with CLAUDE_CODE_RETRY_WATCHDOG sleeps the whole
// Retry-After of a 503 before it tries again, and one without fails the turn
// on a Retry-After over 60 s. Told 60 s, either tries again a minute later.
const DefaultClientRetryAfterMax = 60 * time.Second

// clientRetryAfter is the Retry-After, in seconds, that the caller of r is
// sent for a wait of seconds in this daemon's own 503: at most
// ClientRetryAfterMax for an end client, and the whole wait with the cap off
// or for a peer daemon's forward (X-Pool-Hop). A peer is no session that
// sleeps: the daemon that forwarded the turn reads the status alone
// (classifyAccountSwitch) and answers its own client.
func (s Server) clientRetryAfter(r *http.Request, seconds int64) int64 {
	if s.ClientRetryAfterMax <= 0 || remotePoolInboundHop(r) >= 1 {
		return seconds
	}
	return min(seconds, max(int64(s.ClientRetryAfterMax/time.Second), 1))
}

// capProviderWait caps the Retry-After of a refusal that an end client gets
// from the provider itself, as when the last account meets its limit, and adds
// the real wait to its message. The answer is read first, since that holds the
// account for the whole wait.
func (s Server) capProviderWait(r *http.Request, response *http.Response) {
	now := time.Now()
	until := parseRetryAfter(strings.TrimSpace(response.Header.Get("Retry-After")), now)
	if response.StatusCode < http.StatusBadRequest || until.IsZero() {
		return
	}
	wait := ceilSeconds(until.Sub(now))
	told := s.clientRetryAfter(r, wait)
	if told >= wait {
		return
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, claudeErrorBodyMax+1))
	if err != nil || len(body) > claudeErrorBodyMax {
		response.Body = prefixReadCloser{Reader: io.MultiReader(bytes.NewReader(body), response.Body), Closer: response.Body}
		return
	}
	_ = response.Body.Close()
	header := response.Header.Clone()
	header.Set("Retry-After", strconv.FormatInt(told, 10))
	if said := withWait(decodedUpstreamBody(body, header), wait); said != nil {
		body = said
		header.Del("Content-Encoding")
	}
	header.Set("Content-Length", strconv.Itoa(len(body)))
	response.Header, response.Body, response.ContentLength = header, io.NopCloser(bytes.NewReader(body)), int64(len(body))
}

// withWait is a provider's error body with "(retry after Ns)" at the end of its
// message, or nil for one that says the wait already or is no such error.
func withWait(body []byte, seconds int64) []byte {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var answer map[string]any
	if decoder.Decode(&answer) != nil {
		return nil
	}
	failure, _ := answer["error"].(map[string]any)
	message, ok := failure["message"].(string)
	if _, says := failure["resets_in_seconds"]; !ok || says || retryAfterTokenPattern.MatchString(message) {
		return nil
	}
	failure["message"] = fmt.Sprintf("%s (retry after %ds)", message, seconds)
	said, err := json.Marshal(answer)
	if err != nil {
		return nil
	}
	return said
}

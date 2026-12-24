package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func retryAfterExpiry(header http.Header, now time.Time) time.Time {
	until := parseRetryAfter(strings.TrimSpace(header.Get("Retry-After")), now)
	if until.IsZero() {
		return time.Time{}
	}
	if maximum := now.Add(8 * 24 * time.Hour); until.After(maximum) {
		return maximum
	}
	return until
}

// parseRetryAfter accepts both forms allowed by HTTP: positive delta-seconds
// and an HTTP-date. Past dates and malformed values carry no retry deadline.
func parseRetryAfter(raw string, now time.Time) time.Time {
	if raw == "" {
		return time.Time{}
	}
	var until time.Time
	if seconds, err := strconv.Atoi(raw); err == nil && seconds > 0 {
		until = now.Add(time.Duration(seconds) * time.Second)
	} else if parsed, err := http.ParseTime(raw); err == nil {
		until = parsed
	}
	if !until.After(now) {
		return time.Time{}
	}
	return until
}

func stringField(values map[string]any, key string) string {
	value, _ := values[key].(string)
	return value
}

func responseStatusCanExhaust(status int) bool {
	return status >= 400 && status < 500
}

func normalizedProviderErrorMessage(body []byte) string {
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil {
		return ""
	}
	message := providerErrorMessage(payload)
	return strings.ToLower(strings.Join(strings.Fields(message), " "))
}

// peekResponseBodyPrefix returns up to usageLimitInspectMaxBytes of the
// response body without consuming it, restoring the remainder for the caller.
func peekResponseBodyPrefix(response *http.Response) []byte {
	if response == nil || response.Body == nil {
		return nil
	}
	body := response.Body
	prefix, _ := io.ReadAll(io.LimitReader(body, usageLimitInspectMaxBytes))
	response.Body = prefixReadCloser{Reader: io.MultiReader(bytes.NewReader(prefix), body), Closer: body}
	return prefix
}

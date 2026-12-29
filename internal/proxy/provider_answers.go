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

// relayAnswer hands a provider's answer to the client as it comes, and a copy to
// sink if there is one. When the provider breaks off in the middle, it breaks the
// client's connection too, so that half an answer never looks whole.
func (s Server) relayAnswer(w http.ResponseWriter, r *http.Request, response *http.Response, sink io.Writer) {
	defer response.Body.Close()
	for key, values := range response.Header {
		if !isHopByHopHeader(key) {
			w.Header()[key] = append(w.Header()[key], values...)
		}
	}
	markUpstreamResponse(r.Context(), true)
	w.WriteHeader(response.StatusCode)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, err := response.Body.Read(buf)
		if n > 0 {
			if sink != nil {
				_, _ = sink.Write(buf[:n])
			}
			if _, gone := w.Write(buf[:n]); gone != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err == io.EOF {
			return
		}
		if err != nil {
			if s.Logger != nil && r.Context().Err() == nil {
				s.Logger.Warn("the provider broke off in the middle of an answer", "path", r.URL.Path, "error", err)
			}
			panic(http.ErrAbortHandler)
		}
	}
}

// peekResponseBodyPrefix is the one look into an error answer: its first
// usageLimitInspectMaxBytes, without any compression. The answer stays whole for
// whoever reads it next. One that is longer or breaks off is no JSON, so nobody
// takes it for a refusal that he knows.
func peekResponseBodyPrefix(response *http.Response) []byte {
	if response == nil || response.Body == nil {
		return nil
	}
	body := response.Body
	prefix, _ := io.ReadAll(io.LimitReader(body, usageLimitInspectMaxBytes))
	response.Body = prefixReadCloser{Reader: io.MultiReader(bytes.NewReader(prefix), body), Closer: body}
	return decodedUpstreamBody(prefix, response.Header)
}

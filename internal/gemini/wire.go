package gemini

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// Messages takes turns in the form of Anthropic's Messages, and hands them on in Google's, with the key where that wants it. Everything
// else passes as it is.
func Messages(next http.RoundTripper) http.RoundTripper { return messages{next} }

type messages struct{ next http.RoundTripper }

func (m messages) RoundTrip(r *http.Request) (*http.Response, error) {
	before, ok := strings.CutSuffix(r.URL.Path, "/messages")
	if !ok || r.Method != http.MethodPost || r.Body == nil {
		return m.next.RoundTrip(r)
	}
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		return nil, err
	}
	of, turn, err := ask(body)
	if err == errOnlyNew { // what Anthropic says of a thread that it no longer has, and Claude Code then sends the whole chat
		said, _ := json.Marshal(object{"type": "error", "error": object{"type": "not_found_error", "message": err.Error(), "details": object{"error_code": "thread_not_found"}}})
		return answer(&http.Response{Request: r}, http.StatusNotFound, said), nil
	}
	if err != nil {
		return answer(&http.Response{Request: r}, http.StatusBadRequest, refusal([]byte(`{"error":{"code":400,"message":`+strconv.Quote(err.Error())+`}}`))), nil
	}
	out := r.Clone(r.Context())
	verb := ":generateContent"
	if out.URL.RawQuery = ""; of.Stream {
		verb, out.URL.RawQuery = ":streamGenerateContent", "alt=sse"
	}
	out.URL.Path, out.URL.RawPath = strings.TrimSuffix(before, "/openai")+"/models/"+of.Model+verb, ""
	out.Header = http.Header{"Content-Type": {"application/json"}, "X-Goog-Api-Key": {strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")}}
	if name := r.Header["User-Agent"]; name != nil {
		out.Header["User-Agent"] = name
	}
	out.ContentLength = int64(len(turn))
	out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(turn)), nil }
	out.Body, _ = out.GetBody()
	response, err := m.next.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	if response.StatusCode == http.StatusOK && of.Stream {
		response.Header.Del("Content-Length")
		response.ContentLength, response.Body = -1, newStream(of.Model, response.Body)
		return response, nil
	}
	said, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		return answer(response, response.StatusCode, refusal(said)), nil
	}
	said, status := whole(of.Model, said)
	return answer(response, status, said), nil
}

// answer puts a body and a status into a response.
func answer(r *http.Response, status int, body []byte) *http.Response {
	if r.Header == nil {
		r.Header, r.Proto, r.ProtoMajor, r.ProtoMinor = http.Header{}, "HTTP/1.1", 1, 1
	}
	r.StatusCode, r.Status = status, strconv.Itoa(status)+" "+http.StatusText(status)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	r.ContentLength, r.Body = int64(len(body)), io.NopCloser(bytes.NewReader(body))
	return r
}

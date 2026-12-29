package proxy

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// What a Codex turn has used stands in the last event of its stream, one line with all instructions, tools and items in it, so
// hundreds of kB. It is counted wherever it stands in there, and whether or not ChatGPT says that it sends a stream: some answers
// come without a type (upstream's #450, with a real one in testdata). The client gets each byte, and is told that it is a stream.
func TestProxyRecordsTokenUsageForCodexStreams(t *testing.T) {
	captured, err := os.ReadFile("testdata/codex-responses-no-content-type.http")
	if err != nil {
		t.Fatal(err)
	}
	_, captured, _ = bytes.Cut(captured, []byte("\r\n\r\n"))
	const usage = `"usage":{"input_tokens":91234,"input_tokens_details":{"cached_tokens":88000},"output_tokens":812,"output_tokens_details":{"reasoning_tokens":300},"total_tokens":92046}`
	long := `"instructions":"` + strings.Repeat(`Follow the \"usage\":{\"input_tokens\":7} rules. `, 12000) + `"`
	stream := func(fields ...string) string {
		return `data: {"type":"response.created","response":{"id":"resp_1","usage":null}}` + "\n\n" +
			`data: {"type":"response.completed","response":{"id":"resp_1",` + strings.Join(fields, ",") + "}}\n\n"
	}
	for _, c := range []struct {
		name, stream, label              string
		input, cached, output, reasoning int64
	}{
		{"a real one without a type", string(captured), "", 36024, 0, 5, 0},
		{"at the end", stream(long, usage), "text/event-stream", 91234, 88000, 812, 300},
		{"at the beginning", stream(usage, long), "text/event-stream", 91234, 88000, 812, 300},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header()["Content-Type"] = nil // or Go's server finds one
				if c.label != "" {
					w.Header().Set("Content-Type", c.label)
				}
				for _, event := range strings.SplitAfter(c.stream, "\n\n") {
					_, _ = io.WriteString(w, event)
					w.(http.Flusher).Flush()
				}
			}))
			defer pool.Close()
			server := codexEgressServer(t, mustParseURL(t, pool.URL), nil, 1)
			server.TokenUsage = NewTokenUsageRecorder("", nil)
			proxy := httptest.NewServer(server.Handler())
			defer proxy.Close()

			packer, _ := zstd.NewWriter(nil) // Codex packs what it sends, and the model's name is in there
			request, _ := http.NewRequest(http.MethodPost, proxy.URL+"/responses", bytes.NewReader(packer.EncodeAll([]byte(`{"model":"gpt-6-astra","input":[]}`), nil)))
			request.Header = http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"zstd"}, "Session-Id": {"chat"}}
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if got, _ := io.ReadAll(response.Body); string(got) != c.stream || response.Header.Get("Content-Type") != "text/event-stream" {
				t.Errorf("the client gets %d of %d bytes, or others, of the type %q", len(got), len(c.stream), response.Header.Get("Content-Type"))
			}
			awaitTokenUsageRequests(t, server.TokenUsage, 1)
			if row := singleTokenUsageRow(t, server.TokenUsage, nil); row.Model != "gpt-6-astra" || row.RequestsWithoutUsage != 0 ||
				row.InputTokens != c.input || row.CachedInputTokens != c.cached || row.OutputTokens != c.output || row.ReasoningOutputTokens != c.reasoning {
				t.Errorf("counted %+v", row)
			}
		})
	}
}

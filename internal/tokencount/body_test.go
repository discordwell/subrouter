package tokencount

import (
	"cmp"
	"strings"
	"testing"
)

// The answers that no story sends. Usage is read off the bytes as they pass, so
// each one is read whole and in small pieces.
func TestUsageIsReadInEveryShape(t *testing.T) {
	const sse, plain = "text/event-stream; charset=utf-8", "application/json"
	const written = `"input_tokens":10,"cache_read_input_tokens":2000,"cache_creation_input_tokens":5000`
	const split = `,"cache_creation":{"ephemeral_5m_input_tokens":300,"ephemeral_1h_input_tokens":4700}`
	claude := Usage{InputTokens: 7010, CachedInputTokens: 2000, CacheWriteInputTokens: 5000,
		CacheWrite5mInputTokens: 300, CacheWrite1hInputTokens: 4700, OutputTokens: 90, AnthropicShaped: true}
	claudeStream := func(end string) string {
		return `data: {"type":"message_start","message":{"model":"claude-opus-5-5","usage":{` + written + split + `,"output_tokens":1,"speed":"standard"}}}` + "\n\n" +
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{` + end + `,"output_tokens":90}}` + "\n\n" +
			`data: {"type":"message_stop"}` + "\n\n"
	}
	claudeFast := claude
	claudeFast.Fast = true
	for _, test := range []struct {
		name, contentType, body string
		wantModel               string
		want                    Usage
	}{
		{"a last event longer than what is kept of a line (#442)", sse,
			`data: {"type":"response.completed","response":{"model":"gpt-5-codex","output":[{"type":"message","content":[{"type":"output_text","text":"` + strings.Repeat("x", lineKeepBytes+10_000) +
				`"}]}],"usage":{"input_tokens":50,"input_tokens_details":{"cached_tokens":10},"output_tokens":7,"output_tokens_details":{"reasoning_tokens":2}},"metadata":{}}}` + "\r\n\r\n",
			"gpt-5-codex", Usage{InputTokens: 50, CachedInputTokens: 10, OutputTokens: 7, ReasoningOutputTokens: 2}},
		{"responses json that quotes another usage", plain,
			`{"object":"response","model":"gpt-6.2-sol","output":[{"type":"message","content":[{"type":"output_text","text":"\"usage\":{\"input_tokens\":999}"}]}],"usage":{"input_tokens":900,"input_tokens_details":{"cached_tokens":100,"cache_write_tokens":800},"output_tokens":5}}`,
			"gpt-6.2-sol", Usage{InputTokens: 900, CachedInputTokens: 100, CacheWriteInputTokens: 800, OutputTokens: 5}},
		{"chat completions json", plain,
			`{"object":"chat.completion","model":"kimi-k2","choices":[],"usage":{"prompt_tokens":20,"completion_tokens":8,"prompt_tokens_details":{"cached_tokens":6},"completion_tokens_details":{"reasoning_tokens":3}}}`,
			"kimi-k2", Usage{InputTokens: 20, CachedInputTokens: 6, OutputTokens: 8, ReasoningOutputTokens: 3}},
		{"claude, whose end repeats the usage", sse, claudeStream(written + split), "claude-opus-5-5", claude},
		{"claude, whose end repeats it without the split", sse, claudeStream(written), "claude-opus-5-5", claude},
		{"claude json in fast mode", plain,
			`{"type":"message","model":"claude-opus-5-5","content":[],"usage":{` + written + split + `,"output_tokens":90,"speed":"fast"}}`, "claude-opus-5-5", claudeFast},
		{"a stream that breaks off", sse,
			`data: {"type":"response.created","response":{"model":"gpt-5"}}` + "\n\n" + `data: {"type":"response.output`, "gpt-5", Usage{}},
		{"json that breaks off", plain, `{"usage":{"input_tokens":`, "", Usage{}},
	} {
		for _, chunk := range []int{0, 1, 13} {
			body, rest := NewBody(test.contentType), []byte(test.body)
			for len(rest) > 0 {
				n := min(cmp.Or(chunk, len(rest)), len(rest))
				body.Write(rest[:n])
				rest = rest[n:]
			}
			if got := body.Finish(); got.Usage != test.want || got.Model != test.wantModel || got.Known != (test.want != Usage{}) {
				t.Errorf("%s, %d bytes at a time: %+v, want %+v of %q", test.name, chunk, got, test.want, test.wantModel)
			}
		}
	}
}

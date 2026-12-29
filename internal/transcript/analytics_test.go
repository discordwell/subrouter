package transcript

import (
	"path/filepath"
	"strings"
	"testing"
)

// Until 2026-12-29 the dashboard showed no input, no cached tokens and no model for Claude, whose answers name them elsewhere. The
// input is the whole prompt for each of them.
func TestAnalyzeReadsEachProvidersAnswer(t *testing.T) {
	for name, answer := range map[string]string{
		"claude, streamed": "event: message_start\n" +
			`data: {"type":"message_start","message":{"model":"m","usage":{"input_tokens":20,"cache_read_input_tokens":900,"cache_creation_input_tokens":80,"output_tokens":1}}}` + "\n\n" +
			"event: message_delta\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":50}}` + "\n\n",
		"claude, whole":    `{"type":"message","model":"m","usage":{"input_tokens":20,"cache_read_input_tokens":900,"cache_creation_input_tokens":80,"output_tokens":50}}`,
		"responses":        `{"type":"response.completed","response":{"model":"m","usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":900},"output_tokens":50,"total_tokens":1050}}}`,
		"chat completions": "data: {\"model\":\"m\",\"usage\":{\"prompt_tokens\":1000,\"prompt_tokens_details\":{\"cached_tokens\":900},\"completion_tokens\":50}}\n\ndata: [DONE]\n",
	} {
		dir := t.TempDir()
		recorder := NewRecorder(dir)
		recorder.RecordMeta("agent", "chat", map[string]any{"account": "a@example.com"})
		recorder.RecordPayload("agent", "chat", "http_body", "client_to_upstream", []byte(`{"model":"m","usage":{"input_tokens":7}}`), nil)
		recorder.RecordPayload("agent", "chat", "http_body", "upstream_to_client", []byte(answer), nil)
		if err := recorder.Close(); err != nil {
			t.Fatal(err)
		}
		got, err := Analyze(dir)
		if err != nil || len(got.ByModel) != 1 || got.ByModel[0].Key != "m" || len(got.ByAccount) != 1 || got.ByAccount[0].Key != "a@example.com" || len(got.Timeline) != 1 {
			t.Errorf("%s: %+v (%v)", name, got, err)
			continue
		}
		if got := got.Totals; got.Requests != 1 || got.InputTokens != 1000 || got.CachedInputTokens != 900 || got.OutputTokens != 50 || got.TotalTokens != 1050 {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// The proxy has written "user_hash" rather than "user" since 2026-08-27; by_user must still group by
// person instead of collapsing every request into "unknown".
//
// Ported from upstream #423 (e3b3a91). The Recorder buffers since upstream #394, so the test flushes
// before it reads. The summaries check also pins the count first, so an empty ListSummaries cannot
// pass the per-summary loop vacuously.
func TestAnalyzeGroupsByUserHash(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "transcripts")
	recorder := NewRecorder(dir)
	usage := []byte(`{"type":"response.completed","response":{"model":"gpt-5.5","usage":{"input_tokens":10,"output_tokens":1,"total_tokens":11}}}`)
	for session, hash := range map[string]string{"session-1:0": "aaaa1111", "session-2:0": "bbbb2222"} {
		recorder.RecordMeta("codex", session, map[string]any{"user_hash": hash, "account": "acct"})
		recorder.RecordPayload("codex", session, "websocket_message", "upstream_to_client", usage, nil)
	}
	if err := recorder.Flush(); err != nil {
		t.Fatal(err)
	}
	analytics, err := Analyze(dir)
	if err != nil {
		t.Fatal(err)
	}
	users := map[string]bool{}
	for _, row := range analytics.ByUser {
		users[row.Key] = true
	}
	if len(users) != 2 || !users["user:aaaa1111"] || !users["user:bbbb2222"] {
		t.Fatalf("ByUser = %+v, want user:aaaa1111 and user:bbbb2222", analytics.ByUser)
	}
	summaries, err := ListSummaries(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 2 {
		t.Fatalf("summaries = %+v, want one per session", summaries)
	}
	for _, summary := range summaries {
		if !strings.HasPrefix(summary.User, "user:") {
			t.Fatalf("summary User = %q, want a user: hash", summary.User)
		}
	}
}

func TestChunkedPayloadsReassembleForRawSessionAndAnalytics(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "transcripts")
	recorder := NewRecorder(dir)
	body := []byte("data: {\"response\":{\"model\":\"gpt-5.5\",\"usage\":{\"input_tokens\":10,\"output_tokens\":2,\"total_tokens\":12}}}\n\ndata: [DONE]\n")

	recorder.RecordMeta("codex", "session-1:0", map[string]any{
		"user":    "user@example.com",
		"account": "account@example.com",
	})
	recorder.RecordPayloadChunk("codex", "session-1:0", "http_body", "upstream_to_client", "stream-1", 0, 0, body[:40], map[string]any{"status": 200})
	recorder.RecordPayloadChunk("codex", "session-1:0", "http_body", "upstream_to_client", "stream-1", 1, 40, body[40:], map[string]any{"status": 200})
	recorder.RecordPayloadSummary("codex", "session-1:0", "http_body", "upstream_to_client", "stream-1", int64(len(body)), "sha", 2, map[string]any{"status": 200})

	if err := recorder.Flush(); err != nil {
		t.Fatal(err)
	}
	events, err := ReadRawSession(dir, "codex", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if got := events[len(events)-1].BodyText; got != string(body) {
		t.Fatalf("BodyText = %q, want %q", got, string(body))
	}

	summaries, err := ListSummaries(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 1 || summaries[0].Usage.TotalTokens != 12 || !summaries[0].HasBodies {
		t.Fatalf("Summaries = %+v, want chunked 12-token summary", summaries)
	}

	if err := recorder.Flush(); err != nil {
		t.Fatal(err)
	}
	analytics, err := Analyze(dir)
	if err != nil {
		t.Fatal(err)
	}
	if analytics.Totals.TotalTokens != 12 || analytics.Totals.Requests != 1 {
		t.Fatalf("Totals = %+v, want one 12-token request", analytics.Totals)
	}
}

package transcript

import "testing"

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

// A long answer is written down in pieces. It is read as one, and counted once.
func TestAnAnswerInPiecesIsReadAsOne(t *testing.T) {
	const answer = "data: {\"response\":{\"model\":\"m\",\"usage\":{\"input_tokens\":10,\"output_tokens\":2,\"total_tokens\":12}}}\n\ndata: [DONE]\n"
	dir := t.TempDir()
	recorder := NewRecorder(dir)
	recorder.RecordPayloadChunk("Claude", "chat:7", "http_body", "upstream_to_client", "one", 0, 0, []byte(answer[:40]), nil)
	recorder.RecordPayload("Claude", "chat:7", "http_body", "client_to_upstream", []byte("between them"), nil)
	recorder.RecordPayloadChunk("Claude", "chat:7", "http_body", "upstream_to_client", "one", 1, 40, []byte(answer[40:]), nil)
	recorder.RecordPayloadSummary("Claude", "chat:7", "http_body", "upstream_to_client", "one", int64(len(answer)), "sha", 2, nil)
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	events, err := ReadRawSession(dir, "claude", "chat")
	if err != nil || events[len(events)-1].BodyText != answer {
		t.Errorf("read as %+v (%v)", events, err)
	}
	if got, err := Analyze(dir); err != nil || got.Totals.TotalTokens != 12 || got.Totals.Requests != 1 {
		t.Errorf("counted as %+v (%v), want one request of 12 tokens", got.Totals, err)
	}
	if got, err := ListSummaries(dir); err != nil || len(got) != 1 || got[0].Usage.TotalTokens != 12 || !got[0].HasBodies || got[0].AgentType != "claude" || got[0].SessionID != "chat" {
		t.Errorf("listed as %+v (%v), want one session of Claude's, with 12 tokens", got, err)
	}
}

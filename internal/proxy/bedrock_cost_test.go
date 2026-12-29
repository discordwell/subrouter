package proxy

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/tokencount"
)

// buildEventStreamFrame wraps an Anthropic streaming event JSON in a minimal AWS
// event-stream frame (empty headers, zeroed CRCs, which the parser ignores).
func buildEventStreamFrame(t *testing.T, eventJSON string) []byte {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"bytes": base64.StdEncoding.EncodeToString([]byte(eventJSON))})
	if err != nil {
		t.Fatal(err)
	}
	total := 16 + len(payload)
	frame := make([]byte, total)
	binary.BigEndian.PutUint32(frame[0:4], uint32(total))
	binary.BigEndian.PutUint32(frame[4:8], 0) // headers length
	// bytes 8:12 prelude CRC (ignored), 12:12+payload payload, last 4 msg CRC.
	copy(frame[12:12+len(payload)], payload)
	return frame
}

func TestBedrockStreamUsageWriterExtractsUsage(t *testing.T) {
	start := buildEventStreamFrame(t, `{"type":"message_start","message":{"usage":{"input_tokens":1200,"cache_read_input_tokens":300,"cache_creation_input_tokens":50}}}`)
	delta1 := buildEventStreamFrame(t, `{"type":"message_delta","usage":{"output_tokens":40}}`)
	delta2 := buildEventStreamFrame(t, `{"type":"message_delta","usage":{"output_tokens":128}}`)

	p := newBedrockStreamUsageWriter()
	// Feed bytes split mid-frame to exercise buffering across writes.
	all := append(append(append([]byte{}, start...), delta1...), delta2...)
	p.Write(all[:7])
	p.Write(all[7:40])
	p.Write(all[40:])

	usage, ok := p.Usage()
	if !ok {
		t.Fatal("expected usage extracted")
	}
	if usage.InputTokens != 1200 || usage.CacheReadTokens != 300 || usage.CacheWriteTokens != 50 {
		t.Fatalf("input usage = %+v", usage)
	}
	if usage.OutputTokens != 128 {
		t.Fatalf("output tokens = %d, want 128 (last cumulative delta)", usage.OutputTokens)
	}
}

// Claude keys and Bedrock counted Opus 5.6 a quarter too high and Haiku 5.5 at ten times its price, and Azure and OpenAI's admin
// keys counted each gpt-6 as nothing: four lists of prices, and a new model reached one of them (found 2026-12-28).
func TestEverySpendIsCountedAtTheTablesPrices(t *testing.T) {
	const m = 1_000_000 // as many new, read, written and answered
	day := time.Now().UTC().Format(time.DateOnly)
	check := func(model string, want float64, counted map[string]float64) {
		for where, got := range counted {
			if math.Abs(got-want) > 1e-9 {
				t.Errorf("%s counts $%v for %s, want $%v", where, got, model, want)
			}
		}
	}
	for _, family := range []string{models.Fable, models.Opus, models.Sonnet, models.Haiku} {
		for _, model := range models.Versions(family) {
			p, _, _ := models.PriceOn(model.ID, day)
			bedrock, _ := models.Bedrock(model.ID)
			check(model.ID, p.New+p.Read+p.ShortWrite+p.Output, map[string]float64{
				"a Claude key": claudeAPIListCostUSD(model.ID, tokencount.Usage{InputTokens: 3 * m, CachedInputTokens: m, CacheWriteInputTokens: m, OutputTokens: m}),
				"Bedrock":      bedrockUsage{InputTokens: m, CacheReadTokens: m, CacheWriteTokens: m, OutputTokens: m}.costUSD(bedrock),
			})
		}
	}
	for _, model := range append(models.Versions("gpt-astra"), models.Versions("gpt-sol")...) {
		p, _, _ := models.PriceOn(model.ID, day)
		check(model.ID, p.New+p.Read+p.Output, map[string]float64{
			"Azure":        azureCodexUsage{InputTokens: 2 * m, CachedTokens: m, OutputTokens: m}.costUSD(model.ID),
			"an admin key": accounts.EstimateCostUSD(model.ID, m, m, m),
		})
	}
}

func TestSummarizeBedrockCost(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bedrock-cost.jsonl")
	appendBedrockCostRecord(path, bedrockCostRecord{Timestamp: nowRFC3339(), Model: "us.anthropic.claude-fable-5", Status: 200, Usage: bedrockUsage{InputTokens: 100, OutputTokens: 200}, CostUSD: 0.011})
	appendBedrockCostRecord(path, bedrockCostRecord{Timestamp: nowRFC3339(), Model: "us.anthropic.claude-sonnet-5", Status: 200, Usage: bedrockUsage{InputTokens: 10, OutputTokens: 20}, CostUSD: 0.0003})

	s := summarizeBedrockCost(path)
	if s.Requests != 2 {
		t.Fatalf("requests = %d, want 2", s.Requests)
	}
	if math.Abs(s.TotalUSD-0.0113) > 1e-9 {
		t.Fatalf("total = %v, want 0.0113", s.TotalUSD)
	}
	if s.InputTokens != 110 || s.OutputTokens != 220 {
		t.Fatalf("tokens in/out = %d/%d, want 110/220", s.InputTokens, s.OutputTokens)
	}
	if _, ok := s.ByModel["claude-fable-5"]; !ok {
		t.Fatalf("expected fable in by-model breakdown: %+v", s.ByModel)
	}

	// Reading a missing file yields an empty summary, not an error.
	empty := summarizeBedrockCost(filepath.Join(dir, "missing.jsonl"))
	if empty.Requests != 0 {
		t.Fatalf("missing file requests = %d, want 0", empty.Requests)
	}
	_ = os.Remove(path)
}

func nowRFC3339() string {
	return "2026-07-03T10:00:00Z"
}

func TestTranscodeBedrockToSSE(t *testing.T) {
	start := buildEventStreamFrame(t, `{"type":"message_start","message":{"usage":{"input_tokens":10}}}`)
	delta := buildEventStreamFrame(t, `{"type":"message_delta","usage":{"output_tokens":7}}`)
	stop := buildEventStreamFrame(t, `{"type":"message_stop"}`)
	stream := append(append(append([]byte{}, start...), delta...), stop...)

	rec := httptest.NewRecorder()
	result := transcodeBedrockToSSE(rec, bytes.NewReader(stream), nil, "", "")
	out := rec.Body.String()
	if !strings.Contains(out, "event: message_start\ndata: {") {
		t.Fatalf("missing message_start SSE frame:\n%s", out)
	}
	if !strings.Contains(out, "event: message_stop\ndata: {") {
		t.Fatalf("missing message_stop SSE frame:\n%s", out)
	}
	if !result.HaveUsage || result.Usage.InputTokens != 10 || result.Usage.OutputTokens != 7 {
		t.Fatalf("usage = %+v ok=%v, want in=10 out=7", result.Usage, result.HaveUsage)
	}
}

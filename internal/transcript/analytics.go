package transcript

import (
	"bytes"
	"encoding/base64"
	"maps"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/discordwell/subrouter/internal/tokencount"
)

type Usage struct {
	Requests          int64 `json:"requests"`
	InputTokens       int64 `json:"input_tokens"`
	CachedInputTokens int64 `json:"cached_input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	ReasoningTokens   int64 `json:"reasoning_tokens"`
	TotalTokens       int64 `json:"total_tokens"`
	PayloadBytes      int64 `json:"payload_bytes"`
}

type UsageGroup struct {
	Key   string `json:"key"`
	Usage Usage  `json:"usage"`
}

type UsageBucket struct {
	Start string `json:"start"`
	Label string `json:"label"`
	Usage Usage  `json:"usage"`
}

type Analytics struct {
	Totals            Usage         `json:"totals"`
	ByUser            []UsageGroup  `json:"by_user"`
	ByAccount         []UsageGroup  `json:"by_account"`
	ByModel           []UsageGroup  `json:"by_model"`
	Timeline          []UsageBucket `json:"timeline"`
	MaxTimelineTokens int64         `json:"max_timeline_tokens"`
	MaxUserTokens     int64         `json:"max_user_tokens"`
	MaxAccountTokens  int64         `json:"max_account_tokens"`
}

type usageRecord struct {
	Timestamp time.Time
	User      string
	Account   string
	Model     string
	Usage     Usage
}

type RawEvent struct {
	Timestamp  string         `json:"timestamp"`
	Type       string         `json:"type"`
	Payload    map[string]any `json:"payload"`
	BodyText   string         `json:"body_text,omitempty"`
	BodyBase64 string         `json:"body_base64,omitempty"`
}

func Analyze(dir string) (Analytics, error) {
	records, err := readUsageRecords(dir)
	if err != nil {
		return Analytics{}, err
	}
	return buildAnalytics(records), nil
}

func ReadRawSession(dir, agentType, sessionID string) ([]RawEvent, error) {
	var events []RawEvent
	_, err := readFile(SessionPath(dir, agentType, sessionID), func(event Event, body []byte) {
		raw := RawEvent{Timestamp: event.Timestamp, Type: event.Type, Payload: maps.Clone(event.Payload)}
		delete(raw.Payload, "body_base64")
		if utf8.Valid(body) {
			raw.BodyText = string(body)
		} else {
			raw.BodyBase64 = base64.StdEncoding.EncodeToString(body)
		}
		events = append(events, raw)
	})
	return events, err
}

func readUsageRecords(dir string) ([]usageRecord, error) {
	var records []usageRecord
	err := eachFile(dir, func(_, path string) error {
		var user, account string
		_, err := readFile(path, func(event Event, body []byte) {
			if next, ok := eventUser(event.Payload); ok {
				user = next
			}
			if next, ok := stringValue(event.Payload["account"]); ok {
				account = next
			}
			if usage, model, ok := usageOf(event, body); ok {
				at, _ := time.Parse(time.RFC3339Nano, event.Timestamp)
				records = append(records, usageRecord{Timestamp: at, User: user, Account: account, Model: model, Usage: usage})
			}
		})
		return err
	})
	return records, err
}

// usageOf is what an answer says that it used. The input includes what came from a cache, whoever the provider is.
func usageOf(event Event, body []byte) (usage Usage, model string, ok bool) {
	if direction, _ := stringValue(event.Payload["direction"]); len(body) == 0 || direction == "client_to_upstream" {
		return Usage{}, "", false
	}
	reader := tokencount.NewBody("")
	reader.Write(body)
	said := reader.Finish()
	if said.InputTokens+said.OutputTokens == 0 {
		return Usage{}, "", false
	}
	usage = Usage{Requests: 1, InputTokens: said.InputTokens, CachedInputTokens: said.CachedInputTokens, OutputTokens: said.OutputTokens,
		ReasoningTokens: said.ReasoningOutputTokens, TotalTokens: said.InputTokens + said.OutputTokens}
	usage.PayloadBytes, _ = numericValue(event.Payload["bytes"])
	return usage, said.Model, true
}

type bodyChunkAccumulator struct {
	streams map[string]*bodyChunkStream
}

type bodyChunkStream struct {
	chunks map[int][]byte
	order  []int
}

func (a *bodyChunkAccumulator) bodyFromEvent(event Event) ([]byte, bool) {
	if encoded, ok := stringValue(event.Payload["body_base64"]); ok {
		body, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, false
		}
		if isBodyChunk(event) {
			a.addChunk(event, body)
			return nil, false
		}
		return body, true
	}
	if isBodyChunkedSummary(event) {
		streamID, ok := stringValue(event.Payload["stream_id"])
		if !ok {
			return nil, false
		}
		return a.take(streamID)
	}
	return nil, false
}

func (a *bodyChunkAccumulator) addChunk(event Event, body []byte) {
	streamID, ok := stringValue(event.Payload["stream_id"])
	if !ok {
		return
	}
	if a.streams == nil {
		a.streams = map[string]*bodyChunkStream{}
	}
	stream := a.streams[streamID]
	if stream == nil {
		stream = &bodyChunkStream{chunks: map[int][]byte{}}
		a.streams[streamID] = stream
	}
	index := len(stream.order)
	if value, ok := numericValue(event.Payload["chunk_index"]); ok {
		index = int(value)
	}
	if _, exists := stream.chunks[index]; !exists {
		stream.order = append(stream.order, index)
	}
	stream.chunks[index] = append([]byte(nil), body...)
}

func (a *bodyChunkAccumulator) take(streamID string) ([]byte, bool) {
	if a.streams == nil {
		return nil, false
	}
	stream := a.streams[streamID]
	if stream == nil {
		return nil, false
	}
	delete(a.streams, streamID)
	sort.Ints(stream.order)
	var body bytes.Buffer
	for _, index := range stream.order {
		body.Write(stream.chunks[index])
	}
	return body.Bytes(), true
}

func isBodyChunk(event Event) bool {
	return boolField(event.Payload, "body_chunk") || strings.HasSuffix(event.Type, "_chunk")
}

func isBodyChunkedSummary(event Event) bool {
	return boolField(event.Payload, "body_chunked")
}

func boolField(values map[string]any, key string) bool {
	value, _ := values[key].(bool)
	return value
}

func buildAnalytics(records []usageRecord) Analytics {
	analytics := Analytics{}
	byUser := map[string]Usage{}
	byAccount := map[string]Usage{}
	byModel := map[string]Usage{}

	var first, last time.Time
	for _, record := range records {
		analytics.Totals.add(record.Usage)
		byUser[orUnknown(record.User)] = addUsage(byUser[orUnknown(record.User)], record.Usage)
		byAccount[orUnknown(record.Account)] = addUsage(byAccount[orUnknown(record.Account)], record.Usage)
		byModel[orUnknown(record.Model)] = addUsage(byModel[orUnknown(record.Model)], record.Usage)
		if !record.Timestamp.IsZero() {
			if first.IsZero() || record.Timestamp.Before(first) {
				first = record.Timestamp
			}
			if last.IsZero() || record.Timestamp.After(last) {
				last = record.Timestamp
			}
		}
	}

	analytics.ByUser = sortedUsageGroups(byUser)
	analytics.ByAccount = sortedUsageGroups(byAccount)
	analytics.ByModel = sortedUsageGroups(byModel)
	analytics.Timeline = buildTimeline(records, first, last)
	for _, bucket := range analytics.Timeline {
		if bucket.Usage.TotalTokens > analytics.MaxTimelineTokens {
			analytics.MaxTimelineTokens = bucket.Usage.TotalTokens
		}
	}
	for _, group := range analytics.ByUser {
		if group.Usage.TotalTokens > analytics.MaxUserTokens {
			analytics.MaxUserTokens = group.Usage.TotalTokens
		}
	}
	for _, group := range analytics.ByAccount {
		if group.Usage.TotalTokens > analytics.MaxAccountTokens {
			analytics.MaxAccountTokens = group.Usage.TotalTokens
		}
	}
	return analytics
}

func buildTimeline(records []usageRecord, first, last time.Time) []UsageBucket {
	if first.IsZero() || last.IsZero() {
		return nil
	}
	size := bucketSize(last.Sub(first))
	start := first.Truncate(size)
	buckets := map[time.Time]Usage{}
	for _, record := range records {
		if record.Timestamp.IsZero() {
			continue
		}
		bucketStart := record.Timestamp.Truncate(size)
		buckets[bucketStart] = addUsage(buckets[bucketStart], record.Usage)
	}

	var out []UsageBucket
	for cursor := start; !cursor.After(last); cursor = cursor.Add(size) {
		usage := buckets[cursor]
		out = append(out, UsageBucket{
			Start: cursor.Format(time.RFC3339),
			Label: cursor.Format(bucketLabelFormat(size)),
			Usage: usage,
		})
	}
	return out
}

func bucketSize(span time.Duration) time.Duration {
	switch {
	case span <= 2*time.Hour:
		return time.Minute
	case span <= 48*time.Hour:
		return time.Hour
	default:
		return 24 * time.Hour
	}
}

func bucketLabelFormat(size time.Duration) string {
	if size < time.Hour {
		return "15:04"
	}
	if size < 24*time.Hour {
		return "Jan 02 15:04"
	}
	return "Jan 02"
}

func sortedUsageGroups(groups map[string]Usage) []UsageGroup {
	out := make([]UsageGroup, 0, len(groups))
	for key, usage := range groups {
		out = append(out, UsageGroup{Key: key, Usage: usage})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Usage.TotalTokens == out[j].Usage.TotalTokens {
			return out[i].Key < out[j].Key
		}
		return out[i].Usage.TotalTokens > out[j].Usage.TotalTokens
	})
	return out
}

func addUsage(left, right Usage) Usage {
	left.add(right)
	return left
}

func (u *Usage) add(other Usage) {
	u.Requests += other.Requests
	u.InputTokens += other.InputTokens
	u.CachedInputTokens += other.CachedInputTokens
	u.OutputTokens += other.OutputTokens
	u.ReasoningTokens += other.ReasoningTokens
	u.TotalTokens += other.TotalTokens
	u.PayloadBytes += other.PayloadBytes
}

func orUnknown(value string) string {
	if strings.TrimSpace(value) == "" {
		return "(unknown)"
	}
	return value
}

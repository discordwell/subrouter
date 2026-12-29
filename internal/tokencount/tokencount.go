// Package tokencount reads what a model's answer used, in every shape in which a provider says so:
// Anthropic messages, OpenAI Responses and chat completions, whole or in pieces.
package tokencount

import (
	"bytes"
	"encoding/json"
	"strings"
)

// Usage is what one answer used, or several added up, as OpenAI counts it: InputTokens is every
// token of the prompt, and those read from the prompt cache and written to it are parts of it.
// ReasoningOutputTokens is a part of OutputTokens. The JSON names are those of token-usage.jsonl.
type Usage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	CacheWriteInputTokens int64 `json:"cache_write_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
	// The part of CacheWriteInputTokens that Anthropic calls written for five minutes and for an
	// hour. What neither covers was not split.
	CacheWrite5mInputTokens int64 `json:"cache_write_5m_input_tokens,omitempty"`
	CacheWrite1hInputTokens int64 `json:"cache_write_1h_input_tokens,omitempty"`
	// AnthropicShaped is usage that names cache reads or writes as Anthropic does: the only
	// kind of turn that can be a cache rebuild.
	AnthropicShaped bool `json:"-"`
	// Fast is a turn that ran in fast mode, which is priced apart and keeps its own prompt cache.
	Fast bool `json:"-"`
}

// Add adds another answer's counts.
func (u *Usage) Add(other Usage) {
	u.InputTokens += other.InputTokens
	u.CachedInputTokens += other.CachedInputTokens
	u.CacheWriteInputTokens += other.CacheWriteInputTokens
	u.OutputTokens += other.OutputTokens
	u.ReasoningOutputTokens += other.ReasoningOutputTokens
	u.CacheWrite5mInputTokens += other.CacheWrite5mInputTokens
	u.CacheWrite1hInputTokens += other.CacheWrite1hInputTokens
}

// NewInputTokens is the input that neither came from the cache nor went into it.
func (u Usage) NewInputTokens() int64 {
	return max(u.InputTokens-u.CachedInputTokens-u.CacheWriteInputTokens, 0)
}

// Answer is what an answer says of itself.
type Answer struct {
	Usage
	// Known is false for an answer that named no usage.
	Known bool
	Model string
	// Stop is why it ended, in the provider's words: an Anthropic stop_reason, a chat
	// completion's finish_reason, or a Responses status ("incomplete:<reason>").
	Stop string
	// Ended is set by the last event of a stream.
	Ended bool
}

// wire is a usage block in any of the three shapes.
type wire struct {
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
	// CacheCreation splits Anthropic's cache writes by lifetime.
	CacheCreation *struct {
		Ephemeral5mInputTokens *int64 `json:"ephemeral_5m_input_tokens"`
		Ephemeral1hInputTokens *int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	// Speed is "fast" on an Anthropic fast-mode turn.
	Speed              string `json:"speed"`
	InputTokensDetails *struct {
		CachedTokens     int64 `json:"cached_tokens"`
		CacheWriteTokens int64 `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
	PromptTokens        *int64 `json:"prompt_tokens"`
	CompletionTokens    *int64 `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (w *wire) anthropic() bool {
	return w.CacheReadInputTokens != nil || w.CacheCreationInputTokens != nil
}

func (w *wire) any() bool {
	return w != nil && (w.InputTokens != nil || w.OutputTokens != nil || w.PromptTokens != nil ||
		w.CompletionTokens != nil || w.anthropic())
}

func (w *wire) fast() bool {
	return strings.EqualFold(strings.TrimSpace(w.Speed), "fast")
}

func int64Value(value *int64) int64 {
	if value == nil || *value < 0 {
		return 0
	}
	return *value
}

// usage converts the block. Anthropic's input_tokens leave out what was read from
// the cache and written to it, so both are added back.
func (w *wire) usage() Usage {
	if w.PromptTokens != nil || w.CompletionTokens != nil {
		usage := Usage{InputTokens: int64Value(w.PromptTokens), OutputTokens: int64Value(w.CompletionTokens)}
		if w.PromptTokensDetails != nil {
			usage.CachedInputTokens = w.PromptTokensDetails.CachedTokens
		}
		if w.CompletionTokensDetails != nil {
			usage.ReasoningOutputTokens = w.CompletionTokensDetails.ReasoningTokens
		}
		return usage
	}
	if w.anthropic() {
		read := int64Value(w.CacheReadInputTokens)
		write := int64Value(w.CacheCreationInputTokens)
		usage := Usage{
			InputTokens:           int64Value(w.InputTokens) + read + write,
			CachedInputTokens:     read,
			CacheWriteInputTokens: write,
			OutputTokens:          int64Value(w.OutputTokens),
			AnthropicShaped:       true,
			Fast:                  w.fast(),
		}
		if w.CacheCreation != nil {
			usage.CacheWrite5mInputTokens = int64Value(w.CacheCreation.Ephemeral5mInputTokens)
			usage.CacheWrite1hInputTokens = int64Value(w.CacheCreation.Ephemeral1hInputTokens)
		}
		return usage
	}
	usage := Usage{InputTokens: int64Value(w.InputTokens), OutputTokens: int64Value(w.OutputTokens)}
	if w.InputTokensDetails != nil {
		usage.CachedInputTokens = w.InputTokensDetails.CachedTokens
		usage.CacheWriteInputTokens = w.InputTokensDetails.CacheWriteTokens
	}
	if w.OutputTokensDetails != nil {
		usage.ReasoningOutputTokens = w.OutputTokensDetails.ReasoningTokens
	}
	return usage
}

// event is what is read of an SSE event, a WebSocket message or a JSON body.
type event struct {
	Type  string `json:"type"`
	Model string `json:"model"`
	Usage *wire  `json:"usage"`
	// Object, Status and IncompleteDetails describe a non-streamed Responses
	// body; StopReason a non-streamed Anthropic one.
	Object            string           `json:"object"`
	Status            string           `json:"status"`
	IncompleteDetails *incomplete      `json:"incomplete_details"`
	StopReason        string           `json:"stop_reason"`
	Delta             json.RawMessage  `json:"delta"`
	Choices           []finishedChoice `json:"choices"`
	Response          *struct {
		Model             string      `json:"model"`
		Status            string      `json:"status"`
		IncompleteDetails *incomplete `json:"incomplete_details"`
		Usage             *wire       `json:"usage"`
	} `json:"response"`
	Message *struct {
		Model      string `json:"model"`
		StopReason string `json:"stop_reason"`
		Usage      *wire  `json:"usage"`
	} `json:"message"`
}

type incomplete struct {
	Reason string `json:"reason"`
}

type finishedChoice struct {
	FinishReason string `json:"finish_reason"`
}

// stopReason is Answer.Stop, "" for an event that does not name it.
func (e event) stopReason() string {
	switch kind := strings.ToLower(e.Type); {
	case endsResponse(kind):
		status := strings.TrimPrefix(kind, "response.")
		var details *incomplete
		if e.Response != nil {
			if e.Response.Status != "" {
				status = e.Response.Status
			}
			details = e.Response.IncompleteDetails
		}
		return responsesStopReason(status, details)
	case kind == "message_delta":
		if len(e.Delta) > 0 && e.Delta[0] == '{' {
			var delta struct {
				StopReason string `json:"stop_reason"`
			}
			if json.Unmarshal(e.Delta, &delta) == nil {
				return delta.StopReason
			}
		}
		return ""
	}
	if e.StopReason != "" {
		return e.StopReason
	}
	if e.Message != nil && e.Message.StopReason != "" {
		return e.Message.StopReason
	}
	for _, choice := range e.Choices {
		if choice.FinishReason != "" {
			return choice.FinishReason
		}
	}
	if e.Object == "response" && e.Status != "" {
		return responsesStopReason(e.Status, e.IncompleteDetails)
	}
	return ""
}

func responsesStopReason(status string, details *incomplete) string {
	status = strings.ToLower(strings.TrimSpace(status))
	if status == "incomplete" && details != nil && strings.TrimSpace(details.Reason) != "" {
		return status + ":" + strings.TrimSpace(details.Reason)
	}
	return status
}

// mayCarryStop is a byte scan for a non-null stop_reason or
// finish_reason key. A chat completion stream names its finish reason in a
// chunk that carries no usage.
func mayCarryStop(payload []byte) bool {
	return bytes.Contains(payload, []byte(`_reason":"`)) || bytes.Contains(payload, []byte(`_reason": "`))
}

func (e event) usageAndModel() (*wire, string) {
	switch {
	case e.Response != nil && e.Response.Usage.any():
		return e.Response.Usage, e.Response.Model
	case e.Message != nil && e.Message.Usage.any():
		return e.Message.Usage, e.Message.Model
	case e.Usage.any():
		return e.Usage, e.Model
	}
	model := e.Model
	if e.Response != nil && e.Response.Model != "" {
		model = e.Response.Model
	}
	if e.Message != nil && e.Message.Model != "" {
		model = e.Message.Model
	}
	return nil, model
}

// Reader folds the events of one answer. Anthropic's streams split the usage: message_start has
// the input and message_delta the final output. Every other shape has one block at the end.
type Reader struct {
	answer Answer
	// hint is the first model named by an event that was skipped without decoding.
	hint string
}

// Answer is what the events so far said.
func (r *Reader) Answer() Answer {
	answer := r.answer
	if answer.Model == "" {
		answer.Model = r.hint
	}
	return answer
}

// Event reads one whole JSON event or body. One that names neither usage nor an end is skipped
// without decoding: most are pieces of text, and those that echo the request are the largest.
func (r *Reader) Event(payload []byte) {
	if !bytes.Contains(payload, []byte(`"usage"`)) && !mayCarryStop(payload) && !MayEnd(payload) {
		if r.hint == "" {
			r.hint = firstJSONStringField(payload, "model")
		}
		return
	}
	var event event
	if json.Unmarshal(payload, &event) != nil {
		return
	}
	r.stopped(event.Type, event.stopReason())
	block, model := event.usageAndModel()
	r.observe(event.Type, block, model)
}

// MayEnd is a quick look at an event: the last one of an answer names what it is, and a piece
// of text does not.
func MayEnd(payload []byte) bool {
	for _, kind := range ends {
		if bytes.Contains(payload, kind) {
			return true
		}
	}
	return false
}

var ends = [][]byte{[]byte(`"response.completed"`), []byte(`"response.incomplete"`), []byte(`"response.failed"`),
	[]byte(`"response.done"`), []byte(`"message_stop"`)}

func endsResponse(kind string) bool {
	switch strings.ToLower(kind) {
	case "response.completed", "response.incomplete", "response.failed", "response.done":
		return true
	}
	return false
}

func (r *Reader) stopped(kind, reason string) {
	r.answer.Ended = r.answer.Ended || endsResponse(kind) || kind == "message_stop"
	if reason = strings.TrimSpace(reason); reason != "" {
		r.answer.Stop = reason
	}
}

func (r *Reader) observe(kind string, block *wire, model string) {
	if r.answer.Model == "" {
		r.answer.Model = model
	}
	if !block.any() {
		return
	}
	next := block.usage()
	used := &r.answer.Usage
	r.answer.Known = true
	if kind != "message_delta" {
		*used = next
		return
	}
	// Output is cumulative. Input fields appear here only on newer API versions and are the
	// final totals then. The split of the writes and the speed stand when they are left out.
	if block.OutputTokens != nil {
		used.OutputTokens = next.OutputTokens
	}
	if block.InputTokens != nil || block.anthropic() {
		used.InputTokens = next.InputTokens
		used.CachedInputTokens = next.CachedInputTokens
		used.CacheWriteInputTokens = next.CacheWriteInputTokens
		used.AnthropicShaped = used.AnthropicShaped || next.AnthropicShaped
	}
	if block.CacheCreation != nil {
		used.CacheWrite5mInputTokens = next.CacheWrite5mInputTokens
		used.CacheWrite1hInputTokens = next.CacheWrite1hInputTokens
	}
	if block.Speed != "" {
		used.Fast = block.fast()
	}
}

// truncated reads a payload too large to keep whole: the event type
// and model come from its head, the usage object from its tail. Inside JSON a
// quote in string content is always escaped, so an unescaped `"usage":{` can
// only be a key, and the last one is the response's own usage because the
// usage block follows the output in every provider's layout.
func (r *Reader) truncated(head, tail []byte) {
	eventType := firstJSONStringField(head, "type")
	model := firstJSONStringField(head, "model")
	r.stopped(eventType, truncatedStopReason(eventType, head))
	marker := []byte(`"usage":`)
	index := bytes.LastIndex(tail, marker)
	if index < 0 {
		r.observe(eventType, nil, model)
		return
	}
	rest := bytes.TrimLeft(tail[index+len(marker):], " \t\r\n")
	if len(rest) == 0 || rest[0] != '{' {
		r.observe(eventType, nil, model)
		return
	}
	var block wire
	if json.NewDecoder(bytes.NewReader(rest)).Decode(&block) != nil {
		r.observe(eventType, nil, model)
		return
	}
	r.observe(eventType, &block, model)
}

// truncatedStopReason reads a Responses terminal event's status from its
// head, where the response object names it before any output.
func truncatedStopReason(eventType string, head []byte) string {
	if !endsResponse(eventType) {
		return ""
	}
	status := strings.TrimPrefix(strings.ToLower(eventType), "response.")
	if index := bytes.Index(head, []byte(`"response":`)); index >= 0 {
		if found := firstJSONStringField(head[index:], "status"); found != "" {
			status = found
		}
	}
	var details *incomplete
	if index := bytes.Index(head, []byte(`"incomplete_details":{`)); index >= 0 {
		details = &incomplete{Reason: firstJSONStringField(head[index:], "reason")}
	}
	return responsesStopReason(status, details)
}

// firstJSONStringField returns the value of the first `"name":"value"` pair in
// a JSON fragment, or "" when it is absent or not a short plain string.
func firstJSONStringField(fragment []byte, name string) string {
	for _, marker := range [][]byte{[]byte(`"` + name + `":"`), []byte(`"` + name + `": "`)} {
		index := bytes.Index(fragment, marker)
		if index < 0 {
			continue
		}
		rest := fragment[index+len(marker):]
		end := bytes.IndexByte(rest, '"')
		if end <= 0 || end > 256 || bytes.IndexByte(rest[:end], '\\') >= 0 {
			return ""
		}
		return string(rest[:end])
	}
	return ""
}

package transcript

import (
	"bytes"
	"encoding/json"
	"slices"
	"unicode/utf8"

	"github.com/discordwell/subrouter/internal/tokencount"
)

// usageScanner reads what a response used and how much of it was thinking, as it streams: an
// event stream, websocket messages or a plain JSON body.
type usageScanner struct {
	carry     []byte
	whole     []byte
	wholeFull bool
	reader    tokencount.Reader
	// parsed is set once the thinking of any message was counted, so the whole-body
	// fallback never counts the same blocks again.
	parsed   bool
	thinking thinkingCounts
}

type thinkingCounts struct {
	blocks, chars, signatureBytes, redactedBytes, encryptedBytes, summaryChars int64
}

// usageCarryMax bounds a partial line kept between chunks.
const usageCarryMax = 4 << 20

// usageWholeMax bounds a non-streaming JSON response kept for usage.
const usageWholeMax = 1 << 20

func (u *usageScanner) feed(data []byte) {
	if len(u.whole) == 0 && !u.wholeFull {
		// An event stream is read line by line; only a plain JSON body needs
		// to be kept whole.
		trimmed := bytes.TrimSpace(data)
		u.wholeFull = len(trimmed) > 0 && trimmed[0] != '{'
	}
	if !u.wholeFull {
		if len(u.whole)+len(data) <= usageWholeMax {
			u.whole = append(u.whole, data...)
		} else {
			u.whole, u.wholeFull = nil, true
		}
	}
	for len(data) > 0 {
		newline := bytes.IndexByte(data, '\n')
		if newline < 0 {
			if len(u.carry)+len(data) <= usageCarryMax {
				u.carry = append(u.carry, data...)
			} else {
				u.carry = nil
			}
			return
		}
		line := data[:newline]
		if len(u.carry) > 0 {
			line = append(u.carry, line...)
			u.carry = nil
		}
		u.line(line)
		data = data[newline+1:]
	}
}

// feedMessage reads one whole JSON message (a websocket frame).
func (u *usageScanner) feedMessage(message []byte) {
	u.parse(message)
}

// endMessage reads what feed held back as one message.
func (u *usageScanner) endMessage() {
	if len(u.carry) > 0 {
		u.parse(u.carry)
		u.carry = nil
	}
}

func (u *usageScanner) line(line []byte) {
	line = bytes.TrimSpace(line)
	line = bytes.TrimPrefix(line, []byte("data:"))
	u.parse(bytes.TrimSpace(line))
}

var thinkingMarkers = [][]byte{[]byte(`thinking`), []byte(`signature`), []byte(`encrypted_content`), []byte(`"reasoning"`)}

func (u *usageScanner) parse(message []byte) {
	if len(message) == 0 || message[0] != '{' {
		return
	}
	u.reader.Event(message)
	if !slices.ContainsFunc(thinkingMarkers, func(marker []byte) bool { return bytes.Contains(message, marker) }) {
		return
	}
	var event struct {
		Type  string `json:"type"`
		Delta *struct {
			Thinking  string `json:"thinking"`
			Signature string `json:"signature"`
		} `json:"delta"`
		// Anthropic streaming thinking.
		ContentBlock *reasoningBlock `json:"content_block"`
		// Anthropic non-streaming content.
		Content []reasoningBlock `json:"content"`
		// OpenAI Responses reasoning items.
		Item   *reasoningItem  `json:"item"`
		Output []reasoningItem `json:"output"`
	}
	if json.Unmarshal(message, &event) != nil {
		return
	}
	u.parsed = true
	if event.Delta != nil {
		u.thinking.chars += int64(utf8.RuneCountInString(event.Delta.Thinking))
		u.thinking.signatureBytes += int64(len(event.Delta.Signature))
	}
	if event.ContentBlock != nil {
		u.addBlock(*event.ContentBlock)
	}
	for _, block := range event.Content {
		u.addBlock(block)
	}
	if event.Type == "response.output_item.done" && event.Item != nil {
		u.addItem(*event.Item)
	}
	if event.Type == "" {
		// A non-streaming Responses body lists its output at the top level.
		for _, item := range event.Output {
			u.addItem(item)
		}
	}
}

type reasoningBlock struct {
	Type      string `json:"type"`
	Thinking  string `json:"thinking"`
	Signature string `json:"signature"`
	Data      string `json:"data"`
}

type reasoningItem struct {
	Type             string `json:"type"`
	EncryptedContent string `json:"encrypted_content"`
	Summary          []struct {
		Text string `json:"text"`
	} `json:"summary"`
}

// addBlock counts one Anthropic thinking or redacted_thinking block. In a
// stream the block starts empty and its text and signature arrive as deltas.
func (u *usageScanner) addBlock(block reasoningBlock) {
	switch block.Type {
	case "thinking":
		u.thinking.blocks++
		u.thinking.chars += int64(utf8.RuneCountInString(block.Thinking))
		u.thinking.signatureBytes += int64(len(block.Signature))
	case "redacted_thinking":
		u.thinking.blocks++
		u.thinking.redactedBytes += int64(len(block.Data))
	}
}

// addItem counts one OpenAI reasoning item, once (from its done event).
func (u *usageScanner) addItem(item reasoningItem) {
	if item.Type != "reasoning" {
		return
	}
	u.thinking.blocks++
	u.thinking.encryptedBytes += int64(len(item.EncryptedContent))
	for _, part := range item.Summary {
		u.thinking.summaryChars += int64(utf8.RuneCountInString(part.Text))
	}
}

func (u *usageScanner) result() (tokencount.Answer, thinkingCounts) {
	u.endMessage()
	if !u.parsed && len(u.whole) > 0 {
		// A non-streaming JSON body, possibly pretty-printed over many lines.
		u.parse(bytes.TrimSpace(u.whole))
	}
	u.whole = nil
	return u.reader.Answer(), u.thinking
}

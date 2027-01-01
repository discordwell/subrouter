package gemini

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// An answered piece of Google's: all of an answer, or the next of a stream.
type piece struct {
	Candidates []struct {
		Content      content
		FinishReason string `json:"finishReason"`
	}
	Blocked struct {
		Reason string `json:"blockReason"`
	} `json:"promptFeedback"`
	Usage struct {
		Prompt  int `json:"promptTokenCount"`
		Tools   int `json:"toolUsePromptTokenCount"`
		Cached  int `json:"cachedContentTokenCount"`
		Out     int `json:"candidatesTokenCount"`
		Thought int `json:"thoughtsTokenCount"`
	} `json:"usageMetadata"`
	ID    string `json:"responseId"`
	Error json.RawMessage
}

type object = map[string]any

// A teller says an answer of Google's again as events of the Messages API.
type teller struct {
	tell   func(event string, what object)
	model  string
	index  int    // of the block that is open, or comes next
	open   string // its type, "" for none
	calls  bool
	began  bool
	ended  bool
	failed bool
}

func (t *teller) take(p piece) {
	if t.ended {
		return
	}
	if len(p.Error) > 0 {
		t.fail(words(p.Error))
		return
	}
	usage := object{"input_tokens": p.Usage.Prompt + p.Usage.Tools - p.Usage.Cached, "cache_read_input_tokens": p.Usage.Cached, "cache_creation_input_tokens": 0,
		"output_tokens": p.Usage.Out + p.Usage.Thought}
	if !t.began {
		t.began = true
		t.tell("message_start", object{"message": object{"id": "msg_" + cmp.Or(letters.ReplaceAllString(p.ID, ""), rand.Text()), "type": "message", "role": "assistant",
			"model": t.model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": usage}})
	}
	why := p.Blocked.Reason
	if len(p.Candidates) > 0 {
		for _, one := range p.Candidates[0].Content.Parts {
			t.part(one)
		}
		why = p.Candidates[0].FinishReason
	}
	stop := ""
	switch {
	case why == "":
		return
	case why == "STOP" && t.calls:
		stop = "tool_use"
	case why == "STOP":
		stop = "end_turn"
	case why == "MAX_TOKENS":
		stop = "max_tokens"
	case strings.Contains(why, "MALFORMED"), strings.Contains(why, "TOOL_CALL"), why == "MISSING_THOUGHT_SIGNATURE", why == "OTHER": // another try may go well
		t.fail("api_error", "Gemini ended its answer with "+why)
		return
	default:
		stop = "refusal"
	}
	t.close("")
	t.tell("message_delta", object{"delta": object{"stop_reason": stop, "stop_sequence": nil}, "usage": usage})
	t.tell("message_stop", object{})
	t.ended = true
}

func (t *teller) part(p part) {
	switch {
	case p.Call != nil:
		if t.open != "thinking" && p.Signature != "" {
			t.begin("thinking", object{"thinking": "", "signature": ""})
		}
		t.close(p.Signature)
		id := letters.ReplaceAllString(p.Call.ID, "_")
		t.begin("tool_use", object{"id": cmp.Or(id, "toolu_"+rand.Text()), "name": p.Call.Name, "input": object{}})
		t.more(object{"type": "input_json_delta", "partial_json": cmp.Or(string(p.Call.Args), "{}")})
		t.close("")
		t.calls = true
	case p.Text == "": // a signature alone, at the end of a text. Google does not want it back
	case p.Thought:
		t.begin("thinking", object{"thinking": "", "signature": ""})
		t.more(object{"type": "thinking_delta", "thinking": p.Text})
	default:
		t.begin("text", object{"text": ""})
		t.more(object{"type": "text_delta", "text": p.Text})
	}
}

// letters are those that an ID may not have at Anthropic.
var letters = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// begin opens a block, unless one of this type is open.
func (t *teller) begin(kind string, empty object) {
	if t.open == kind {
		return
	}
	t.close("")
	empty["type"] = kind
	t.tell("content_block_start", object{"index": t.index, "content_block": empty})
	t.open = kind
}

func (t *teller) more(delta object) {
	t.tell("content_block_delta", object{"index": t.index, "delta": delta})
}

// close ends the open block. One of thinking gets the signature of the call behind it.
func (t *teller) close(signature string) {
	if t.open == "" {
		return
	}
	if t.open == "thinking" {
		t.more(object{"type": "signature_delta", "signature": mark + signature})
	}
	t.tell("content_block_stop", object{"index": t.index})
	t.index++
	t.open = ""
}

func (t *teller) fail(kind, said string) {
	t.tell("error", object{"error": object{"type": kind, "message": said}})
	t.ended, t.failed = true, true
}

// whole is an answer in one piece.
func whole(model string, body []byte) (message []byte, status int) {
	var p piece
	var all object
	var list []object
	t := teller{model: model, tell: func(event string, what object) {
		switch event {
		case "message_start":
			all = what["message"].(object)
		case "content_block_start":
			list = append(list, what["content_block"].(object))
		case "content_block_delta":
			last, delta := list[len(list)-1], what["delta"].(object)
			for _, field := range []string{"text", "thinking", "signature"} {
				if more, ok := delta[field].(string); ok {
					last[field] = last[field].(string) + more
				}
			}
			if args, ok := delta["partial_json"].(string); ok {
				last["input"] = json.RawMessage(args)
			}
		case "message_delta":
			all["stop_reason"], all["usage"] = what["delta"].(object)["stop_reason"], what["usage"]
		case "error":
			what["type"], all = "error", what
		}
	}}
	if json.Unmarshal(body, &p) != nil {
		t.fail("api_error", "Gemini's answer is no JSON")
	} else if t.take(p); !t.ended {
		t.fail("api_error", "Gemini's answer has no end")
	}
	if t.failed {
		status = http.StatusBadGateway
	} else {
		all["content"], status = append([]object{}, list...), http.StatusOK
	}
	message, _ = json.Marshal(all)
	return message, status
}

// stream says a stream of Google's again, event by event as it comes. One that breaks off breaks here too.
type stream struct {
	io.Closer
	lines *bufio.Reader
	t     teller
	ready bytes.Buffer
	ended error
}

func newStream(model string, from io.ReadCloser) *stream {
	s := &stream{Closer: from, lines: bufio.NewReader(from)}
	s.t = teller{model: model, tell: func(event string, what object) {
		what["type"] = event
		text, _ := json.Marshal(what)
		fmt.Fprintf(&s.ready, "event: %s\ndata: %s\n\n", event, text)
	}}
	return s
}

func (s *stream) Read(p []byte) (int, error) {
	for s.ready.Len() == 0 {
		if s.ended != nil {
			if s.ended == io.EOF && !s.t.ended {
				s.ended = io.ErrUnexpectedEOF
			}
			return 0, s.ended
		}
		var line []byte
		line, s.ended = s.lines.ReadBytes('\n')
		if text, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			var next piece
			if json.Unmarshal(text, &next) == nil {
				s.t.take(next)
			}
		}
	}
	return s.ready.Read(p)
}

var (
	tooLong = regexp.MustCompile(`input token count(?: \((\d+)\))? exceeds the maximum number of tokens allowed \(?(\d+)`)
	kinds   = map[int]string{400: "invalid_request_error", 401: "authentication_error", 402: "billing_error", 403: "permission_error", 404: "not_found_error", 413: "request_too_large",
		429: "rate_limit_error", 503: "overloaded_error"}
)

// words are the type and the message of an error of Google's, as Anthropic would have them.
func words(raw json.RawMessage) (kind, said string) {
	var e struct {
		Code    int
		Message string
	}
	_ = json.Unmarshal(raw, &e)
	if found := tooLong.FindStringSubmatch(e.Message); found != nil {
		// Claude Code reads the two numbers, and then makes its chat shorter.
		e.Message = fmt.Sprintf("prompt is too long: %s tokens > %s maximum", cmp.Or(found[1], found[2]+"0"), found[2])
	}
	return cmp.Or(kinds[e.Code], "api_error"), cmp.Or(e.Message, "Gemini failed without a word")
}

// refusal is an error of Google's that Claude Code can read. Google's own fields stay in it, for whoever reads what it means for the
// account.
func refusal(body []byte) []byte {
	var list []json.RawMessage
	if json.Unmarshal(body, &list) == nil && len(list) > 0 {
		body = list[0]
	}
	var of struct{ Error json.RawMessage }
	_ = json.Unmarshal(body, &of)
	fields := object{}
	_ = json.Unmarshal(of.Error, &fields)
	fields["type"], fields["message"] = words(of.Error)
	out, _ := json.Marshal(object{"type": "error", "error": fields})
	return out
}

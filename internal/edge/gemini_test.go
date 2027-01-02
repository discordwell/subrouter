//go:build edge

package edge

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

func init() { scenarios = append(scenarios, geminiStories...) }

// byGemini answers a turn in Google's own form. The key and what it is answered are byKey's.
func (w *World) byGemini(rw http.ResponseWriter, r *http.Request, path, says string, body []byte) {
	what := string(body)
	if begins, rest, chat := strings.Cut(what, `"contents":[`); chat { // of a chat its last three messages tell enough
		if all := strings.Split(rest, `{"role":`); len(all) > 4 {
			what = fmt.Sprintf(`%s"contents":[%d before, {"role":%s`, begins, len(all)-4, strings.Join(all[len(all)-3:], `{"role":`))
		}
	}
	w.tape.line("  Google gets %s?%s with %s\n    %s", path, r.URL.RawQuery, r.Header.Get("X-Goog-Api-Key"), what)
	w.mu.Unlock()
	first, last, wrong := neon(body)
	if wrong != "" {
		says = fmt.Sprintf(`400 {"error":{"code":400,"message":%q,"status":"INVALID_ARGUMENT"}}`, wrong)
	}
	if status, words, ok := strings.Cut(says, " "); ok {
		code := 0
		fmt.Sscan(status, &code)
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(code)
		fmt.Fprint(rw, words)
		return
	}
	if !strings.HasSuffix(path, ":streamGenerateContent") {
		rw.Header().Set("Content-Type", "application/json")
		fmt.Fprint(rw, last)
		return
	}
	rw.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(rw, "data: ", first, "\r\n\r\n")
	rw.(http.Flusher).Flush()
	if says == "cut" { // it ends like a whole answer, and the last piece is missing
		return
	}
	fmt.Fprint(rw, "data: ", last, "\r\n\r\n")
}

// neon is what Gemini answers to a turn in Google's form, in two pieces. To a question for tools it thinks and then calls two at once,
// signing the first, and it refuses a turn in which that signature or an answer is missing (aistudio.google.com/docs/thought-signatures.md).
func neon(body []byte) (first, last, wrong string) {
	type part struct {
		Text, ThoughtSignature         string
		FunctionCall, FunctionResponse *struct{ ID, Name string }
	}
	var ask struct {
		Contents []struct {
			Role  string
			Parts []part
		}
		Tools []any
	}
	if err := json.Unmarshal(body, &ask); err != nil || len(ask.Contents) == 0 {
		return "", "", fmt.Sprint("no contents: ", err)
	}
	piece := func(parts, end string) string {
		return `{"candidates":[{"content":{"role":"model","parts":[` + parts + `]}` + end + `}],"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":60,"candidatesTokenCount":7,"thoughtsTokenCount":5},"modelVersion":"gemini-4-neon","responseId":"r-1"}`
	}
	began := 0 // of the turn: the last message of a person with more than results in it
	for i, c := range ask.Contents {
		if c.Role == "user" && slices.ContainsFunc(c.Parts, func(p part) bool { return p.FunctionResponse == nil }) {
			began = i
		}
	}
	for i, c := range ask.Contents {
		var calls, answers []string
		for _, p := range c.Parts {
			if p.FunctionCall != nil {
				if calls = append(calls, p.FunctionCall.ID+p.FunctionCall.Name); len(calls) == 1 && i > began && p.ThoughtSignature != "c2ln+/=" && p.ThoughtSignature != "skip_thought_signature_validator" {
					return "", "", fmt.Sprintf("Function call `%s` in the `%d.` content block is missing a `thought_signature`.", p.FunctionCall.Name, i)
				}
			}
		}
		if len(calls) > 0 && i+1 < len(ask.Contents) {
			for _, p := range ask.Contents[i+1].Parts {
				if p.FunctionResponse != nil {
					answers = append(answers, p.FunctionResponse.ID+p.FunctionResponse.Name)
				}
			}
			if !slices.Equal(calls, answers) {
				return "", "", "Please ensure that the number of function response parts is equal to the number of function call parts of the function call turn."
			}
		}
	}
	parts := ask.Contents[len(ask.Contents)-1].Parts
	switch end := parts[len(parts)-1]; {
	case end.FunctionResponse != nil:
		return piece(`{"text":"Both are"}`, ""), piece(`{"text":" read.","thoughtSignature":"dGV4dA=="}`, `,"finishReason":"STOP"`), ""
	case strings.Contains(end.Text, "tools") && len(ask.Tools) > 0:
		return piece(`{"text":"I read two files.","thought":true}`, ""), piece(`{"functionCall":{"id":"c1","name":"Read","args":{"file_path":"/a"}},"thoughtSignature":"c2ln+/="},{"functionCall":{"id":"c2","name":"Read","args":{"file_path":"/b"}}}`, `,"finishReason":"STOP"`), ""
	}
	return piece(`{"text":"hello"}`, ""), piece(`{"text":" world"}`, `,"finishReason":"STOP"`), ""
}

// says is a turn of a chat of Claude Code, which keeps what it was answered, and what came back: the kinds of its blocks and its text.
func (c *codeChat) says(model string, content any) string {
	if content != nil {
		c.messages = append(c.messages, map[string]any{"role": "user", "content": content})
	}
	turn := map[string]any{"model": model, "max_tokens": 32000, "stream": c.streams, "system": []any{map[string]string{"type": "text", "text": "You are Claude Code."}},
		"thinking": map[string]string{"type": "adaptive"}, "output_config": map[string]string{"effort": "max"}, "messages": c.messages,
		"tools": []any{map[string]any{"name": "Read", "description": "reads", "input_schema": map[string]any{"type": "object"}}, map[string]any{"type": "web_search_20250305", "name": "web_search"}}}
	if c.after != "" { // Anthropic keeps what was said before, and is sent only what is new
		turn["thread"], turn["messages"] = map[string]string{"type": "continue", "previous_message_id": c.after}, c.messages[len(c.messages)-1:]
		delete(turn, "system")
		delete(turn, "tools")
	}
	body := must1(json.Marshal(turn))
	req := must1(http.NewRequest("POST", "http://"+door+"/v1/messages?beta=true", bytes.NewReader(body)))
	for name, value := range map[string]string{"Content-Type": "application/json", "Authorization": "Bearer the-clients-own", "User-Agent": "claude-cli/2.1.357", "Anthropic-Version": "2023-06-01", "X-Claude-Code-Session-Id": c.id} {
		req.Header.Set(name, value)
	}
	client := c.m.client()
	defer client.CloseIdleConnections()
	r, err := client.Do(req)
	if err != nil {
		return "no answer"
	}
	defer r.Body.Close()
	raw, err := io.ReadAll(r.Body)
	if r.StatusCode != 200 || err != nil {
		return fmt.Sprintf("%d %s %v", r.StatusCode, raw, err)
	}
	var message struct {
		Content []map[string]any
		Stop    string         `json:"stop_reason"`
		Usage   map[string]any `json:"usage"`
	}
	if !c.streams {
		must(json.Unmarshal(raw, &message))
	}
	for _, line := range strings.Split(string(raw), "\n") {
		var e struct {
			Type         string
			Index        int
			ContentBlock map[string]any `json:"content_block"`
			Delta        map[string]any
			Usage        map[string]any
		}
		if text, ok := strings.CutPrefix(line, "data: "); !ok || json.Unmarshal([]byte(text), &e) != nil {
			continue
		}
		switch e.Type {
		case "content_block_start":
			if e.Index != len(message.Content) {
				return fmt.Sprintf("block %d comes after %d", e.Index, len(message.Content))
			}
			message.Content = append(message.Content, e.ContentBlock)
		case "content_block_delta":
			block := message.Content[e.Index]
			for _, field := range []string{"text", "thinking", "signature"} {
				if more, ok := e.Delta[field].(string); ok {
					block[field] = fmt.Sprint(block[field]) + more
				}
			}
			if args, ok := e.Delta["partial_json"].(string); ok {
				block["input"] = json.RawMessage(args)
			}
		case "message_delta":
			message.Stop, message.Usage = fmt.Sprint(e.Delta["stop_reason"]), e.Usage
		}
	}
	c.messages = append(c.messages, map[string]any{"role": "assistant", "content": message.Content})
	return fmt.Sprintf("by %s, %s, %s, %v", cmp.Or(r.Header.Get("X-Subrouter-Account"), "nobody"), must1(json.Marshal(message.Content)), message.Stop, message.Usage)
}

type codeChat struct {
	m        *Machine
	id       string
	streams  bool
	messages []any
	after    string // the message before, when a turn goes on from it
}

var geminiStories = []Scenario{
	{"a-chat-of-claude-code-goes-to-gemini-and-back", virtual, func(s *Stage) {
		// Google refuses a turn in which its signature is missing, and Claude one that has it. Both programs at the ends are not ours.
		mac := s.lab.machine("mac")
		mac.up()
		mac.hold(&Account{Name: "c1"})
		// The second was done first, and so Claude Code sends it.
		results := []any{map[string]any{"type": "tool_result", "tool_use_id": "c2", "is_error": true, "content": []any{map[string]string{"type": "text", "text": "two"},
			map[string]any{"type": "image", "source": map[string]string{"type": "base64", "media_type": "image/png", "data": "iVBO"}}}},
			map[string]any{"type": "tool_result", "tool_use_id": "c1", "content": "one"}}
		const neon = "gemini-4-neon"
		c := &codeChat{m: mac, id: "s1", streams: true}
		s.say("nobody has a key for Gemini: %s", c.says(neon, "hello, Gemini"))
		c.messages = nil
		google := vendors[slices.IndexFunc(vendors, func(v vendor) bool { return v.name == "gemini" })]
		mac.key(google, "k1", "k2")
		time.Sleep(time.Second)
		s.say("on Claude: %s", c.says(opus, "hello, Claude"))
		c.messages = append(c.messages, map[string]any{"role": "user", "content": "read /c"}, map[string]any{"role": "assistant", "content": []any{
			map[string]string{"type": "thinking", "thinking": "hm", "signature": "of-claude"}, map[string]any{"type": "tool_use", "id": "toolu_1", "name": "Read", "input": map[string]string{"file_path": "/c"}}}})
		s.say("in the middle of a turn with tools it goes over to Gemini: %s", c.says(neon+"[1m]", []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "content": "three"}}))
		c.after = "msg_1"
		s.say("it sends only what is new, and Google, which keeps nothing, is not asked: %s", c.says(neon, "read both, with tools"))
		c.after = ""
		s.say("the whole chat, with a question for tools: %s", c.says(neon, nil))
		s.say("and their results: %s", c.says(neon, results))
		c.streams = false
		s.say("the same without a stream: %s", c.says(neon, "once more, with tools"))
		s.say("and their results: %s", c.says(neon, results))
		c.streams = true
		answered := func(says string) {
			s.mu.Lock()
			s.keys.next = map[string]string{"k1": says, "k2": says}
			s.mu.Unlock()
		}
		answered(`400 {"error":{"code":400,"message":"The input token count (1200000) exceeds the maximum number of tokens allowed (1048576).","status":"INVALID_ARGUMENT"}}`)
		s.say("it is too long, and Claude Code knows that by its own words alone: %s", c.says(neon, "and now?"))
		answered("cut")
		s.say("Google ends before the answer does: %s", c.says(neon, nil))
		answered(google.spent[0])
		s.say("no key has money left: %s", c.says(neon, nil))
		s.say("back on Claude: %s", c.says(opus, nil))
		if all := string(must1(json.Marshal(c.messages))); strings.Count(all, "gemini:c2ln") != 2 {
			s.judge.broke(nothingInternalLeaks, "the chat lost a signature of Google's: %s", all)
		}
	}},
}

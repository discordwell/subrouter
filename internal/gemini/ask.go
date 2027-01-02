// Package gemini lets Claude Code work on Google's models. It puts a turn in the form of Anthropic's Messages into that of Google's
// generateContent, and the answer back. Google's address for OpenAI's form would take a turn too, but shows no thoughts there.
//
// Google signs its thoughts, and wants the signature back with the call that it stands on. Claude Code keeps no such thing on a call, but
// it keeps blocks of thinking with theirs. So Google's goes there, behind mark, in the block before the call. What one side signed the
// other can't read, and it is left out, so a chat may go from Claude to Gemini and back.
//
// Google's documents, read on 2027-01-01: aistudio.google.com/docs/thought-signatures.md, thinking.md and function-calling.md, each with
// ?generate-content=true, and aistudio.google.com/api-reference/generate-content.md.
package gemini

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/discordwell/subrouter/internal/models"
)

const (
	// mark begins the signature of a block of thinking that came from Google.
	mark = "gemini:"
	// unsigned is what Google's documents say to send with a call that another model made.
	unsigned = "skip_thought_signature_validator"
	// mostOut is the most that one answer may have, with the thinking in it.
	mostOut = 65536
)

// asked is what of a turn of Claude Code has a counterpart at Google.
type asked struct {
	Model     string
	MaxTokens int `json:"max_tokens"`
	System    json.RawMessage
	Messages  []struct {
		Role    string
		Content json.RawMessage
	}
	Tools []struct {
		Name, Description string
		InputSchema       json.RawMessage `json:"input_schema"`
	}
	ToolChoice struct{ Type, Name string } `json:"tool_choice"`
	Thinking   struct{ Type string }
	Output     struct {
		Effort string
		Format struct{ Schema json.RawMessage }
	} `json:"output_config"`
	Stop   []string `json:"stop_sequences"`
	Stream bool
	Thread struct{ Type string }
}

// errOnlyNew says that a turn has only what is new in its chat. Anthropic keeps the rest for Claude Code, by its beta of message threads.
// Google keeps nothing, and would answer as if nothing had been said before.
var errOnlyNew = errors.New("the earlier messages of this chat are not kept here: send the whole chat")

type block struct {
	Type, Text, Signature string
	ID, Name              string
	Input                 json.RawMessage
	Of                    string `json:"tool_use_id"`
	Content               json.RawMessage
	IsError               bool   `json:"is_error"`
	ToolName              string `json:"tool_name"`
	Source                struct {
		Type, Data, URL string
		MediaType       string `json:"media_type"`
		Content         json.RawMessage
	}
}

// blocks reads content, which is a list of blocks or one text.
func blocks(raw json.RawMessage) (all []block, err error) {
	if raw = bytes.TrimSpace(raw); len(raw) == 0 || raw[0] == '[' {
		if len(raw) > 0 {
			err = json.Unmarshal(raw, &all)
		}
		return all, err
	}
	one := block{Type: "text"}
	err = json.Unmarshal(raw, &one.Text)
	return []block{one}, err
}

// What Google is sent. The order of the fields is always the same, and so the beginning of a chat is, which Google then has in its cache.
type (
	content struct {
		Role  string `json:"role,omitempty"`
		Parts []part `json:"parts"`
	}
	part struct {
		Text      string  `json:"text,omitempty"`
		Data      *data   `json:"inlineData,omitempty"`
		File      *file   `json:"fileData,omitempty"`
		Call      *call   `json:"functionCall,omitempty"`
		Result    *result `json:"functionResponse,omitempty"`
		Signature string  `json:"thoughtSignature,omitempty"`
		Thought   bool    `json:"thought,omitempty"` // in an answer alone
	}
	data struct {
		MimeType string `json:"mimeType"`
		Data     string `json:"data"`
	}
	file struct {
		MimeType string `json:"mimeType,omitempty"`
		URI      string `json:"fileUri"`
	}
	call struct {
		ID   string          `json:"id,omitempty"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args,omitempty"`
	}
	result struct {
		ID       string            `json:"id,omitempty"`
		Name     string            `json:"name"`
		Response map[string]string `json:"response"`
		Parts    []part            `json:"parts,omitempty"`
	}
	function struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parametersJsonSchema,omitempty"`
	}
	functions struct {
		All []function `json:"functionDeclarations"`
	}
	calling struct {
		Mode  string   `json:"mode"`
		Names []string `json:"allowedFunctionNames,omitempty"`
	}
	choice struct {
		Calling calling `json:"functionCallingConfig"`
	}
	thinking struct {
		Shown bool   `json:"includeThoughts,omitempty"`
		Level string `json:"thinkingLevel,omitempty"`
	}
	config struct {
		Most     int             `json:"maxOutputTokens,omitempty"`
		Stop     []string        `json:"stopSequences,omitempty"`
		Mime     string          `json:"responseMimeType,omitempty"`
		Schema   json.RawMessage `json:"responseJsonSchema,omitempty"`
		Thinking thinking        `json:"thinkingConfig"`
	}
	request struct {
		System   *content    `json:"systemInstruction,omitempty"`
		Tools    []functions `json:"tools,omitempty"`
		Choice   *choice     `json:"toolConfig,omitempty"`
		Contents []content   `json:"contents"`
		Config   config      `json:"generationConfig"`
	}
)

// ask is the turn in Google's form. Its error is for the client to read.
func ask(body []byte) (of asked, out []byte, err error) {
	if err := json.Unmarshal(body, &of); err != nil {
		return of, nil, errors.New("the request is no JSON of the Messages API")
	}
	if of.Thread.Type == "continue" {
		return of, nil, errOnlyNew
	}
	of.Model, _, _ = strings.Cut(of.Model, "[") // gemini-4-neon[1m] tells Claude Code of the longer window
	r := request{Config: config{Most: min(of.MaxTokens, mostOut), Stop: of.Stop, Thinking: thinking{Shown: of.Thinking.Type != "disabled", Level: level(of)}}}
	if r.System, err = system(of.System); err != nil {
		return of, nil, err
	}
	if r.Contents, err = contents(of); err != nil {
		return of, nil, err
	}
	var tools functions
	for _, t := range of.Tools {
		if len(t.InputSchema) > 0 { // one without is Anthropic's own, which runs there
			tools.All = append(tools.All, function{t.Name, t.Description, t.InputSchema})
		}
	}
	if len(tools.All) > 0 {
		r.Tools = []functions{tools}
		switch c := of.ToolChoice; c.Type {
		case "any":
			r.Choice = &choice{calling{Mode: "ANY"}}
		case "tool":
			r.Choice = &choice{calling{Mode: "ANY", Names: []string{c.Name}}}
		case "none":
			r.Choice = &choice{calling{Mode: "NONE"}}
		}
	}
	if schema := of.Output.Format.Schema; len(schema) > 0 {
		r.Config.Mime, r.Config.Schema = "application/json", schema
	}
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(false)
	err = e.Encode(r)
	return of, bytes.TrimSpace(buf.Bytes()), err
}

// level is how hard the model thinks. Without a word of the client's the model has its own. Gemini 4 can't be kept from thinking.
func level(of asked) string {
	switch effort := of.Output.Effort; {
	case of.Thinking.Type == "disabled":
		return "low"
	case effort == "max", effort == "xhigh":
		if models.ThinksHarder(of.Model) {
			return "xhigh"
		}
		return "high"
	default:
		return effort
	}
}

func system(raw json.RawMessage) (*content, error) {
	all, err := blocks(raw)
	if err != nil {
		return nil, fmt.Errorf("system: %w", err)
	}
	c := &content{}
	for _, b := range all {
		// Claude Code's line for Anthropic's bill is another one in each request.
		if b.Text != "" && !strings.HasPrefix(b.Text, "x-anthropic-billing-header:") {
			c.Parts = append(c.Parts, part{Text: b.Text})
		}
	}
	if len(c.Parts) == 0 {
		return nil, nil
	}
	return c, nil
}

func contents(of asked) (all []content, err error) {
	names, order, calls := map[string]string{}, map[string]int{}, 0 // of the calls by their ID, which is all that a result names
	for i, m := range of.Messages {
		list, err := blocks(m.Content)
		if err != nil {
			return nil, fmt.Errorf("messages.%d: %w", i, err)
		}
		c := content{Role: "user"}
		if m.Role == "assistant" {
			c.Role = "model"
		}
		signature, signed := "", false
		for _, b := range list {
			switch b.Type {
			case "thinking":
				signature, _ = strings.CutPrefix(b.Signature, mark)
				if signature == b.Signature {
					signature = "" // another model's
				}
				continue
			case "tool_use":
				calls++
				names[b.ID], order[b.ID] = b.Name, calls
				if signature == "" && !signed {
					signature = unsigned
				}
				signed = true
				c.Parts = append(c.Parts, part{Call: &call{b.ID, b.Name, b.Input}, Signature: signature})
			case "tool_result":
				c.Parts = append(c.Parts, answered(b, names[b.Of])...)
			default:
				if p, ok := plain(b); ok {
					p.Signature = signature
					c.Parts = append(c.Parts, p)
				}
			}
			signature = ""
		}
		// Claude Code sends the results of several calls as they came in. Google wants them in the order of the calls, and before all else.
		slices.SortStableFunc(c.Parts, func(a, b part) int {
			switch {
			case a.Result != nil && b.Result != nil:
				return order[a.Result.ID] - order[b.Result.ID]
			case a.Result != nil:
				return -1
			case b.Result != nil:
				return 1
			}
			return 0
		})
		switch last := len(all) - 1; {
		case len(c.Parts) == 0: // nothing in it that Google could read
		case last >= 0 && all[last].Role == c.Role:
			all[last].Parts = append(all[last].Parts, c.Parts...)
		default:
			all = append(all, c)
		}
	}
	return all, nil
}

// plain is a block that is no call and no result, and false for one of Anthropic's own that Google has no word for.
func plain(b block) (part, bool) {
	switch s := b.Source; {
	case b.Type == "text":
		return part{Text: b.Text}, b.Text != ""
	case b.Type == "tool_reference":
		return part{Text: "The tool " + b.ToolName + " is there now."}, true
	case b.Type != "image" && b.Type != "document":
		return part{}, false
	case s.Type == "base64":
		return part{Data: &data{s.MediaType, s.Data}}, true
	case s.Type == "url":
		return part{File: &file{URI: s.URL}}, true
	case s.Type == "text":
		return part{Text: s.Data}, s.Data != ""
	}
	return part{}, false
}

// inResults are the kinds of file that a result may hold. Others stand behind it.
var inResults = []string{"image/png", "image/jpeg", "image/webp", "application/pdf", "text/plain"}

// answered is the result of a call.
func answered(b block, name string) []part {
	r, behind := &result{ID: b.Of, Name: cmp.Or(name, "unknown")}, []part(nil)
	list, _ := blocks(b.Content)
	var said []string
	for _, one := range list {
		switch p, ok := plain(one); {
		case !ok:
		case p.Text != "":
			said = append(said, p.Text)
		case p.Data != nil && slices.Contains(inResults, p.Data.MimeType):
			r.Parts = append(r.Parts, p)
		default:
			behind = append(behind, p)
		}
	}
	r.Response = map[string]string{map[bool]string{true: "error", false: "output"}[b.IsError]: strings.Join(said, "\n")}
	return append([]part{{Result: r}}, behind...)
}

// WithoutGooglesThoughts takes the blocks of thinking that Google signed out of a turn that goes to Claude, which refuses them. It is
// false for a turn without any, which stays as it is to the byte.
func WithoutGooglesThoughts(body []byte) (freed []byte, had bool) {
	if !bytes.Contains(body, []byte(`"`+mark)) {
		return nil, false
	}
	var turn map[string]json.RawMessage
	var messages []map[string]json.RawMessage
	if json.Unmarshal(body, &turn) != nil || json.Unmarshal(turn["messages"], &messages) != nil {
		return nil, false
	}
	kept := messages[:0]
	for _, m := range messages {
		var list []json.RawMessage
		if json.Unmarshal(m["content"], &list) == nil {
			most := len(list)
			list = slices.DeleteFunc(list, func(raw json.RawMessage) bool {
				var b block
				return json.Unmarshal(raw, &b) == nil && b.Type == "thinking" && strings.HasPrefix(b.Signature, mark)
			})
			if len(list) < most {
				had = true
				if len(list) == 0 {
					continue
				}
				m["content"], _ = json.Marshal(list)
			}
		}
		kept = append(kept, m)
	}
	turn["messages"], _ = json.Marshal(kept)
	freed, err := json.Marshal(turn)
	return freed, had && err == nil
}

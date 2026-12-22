//go:build edge

package edge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// Trouble is a way that is closed for a while: from one machine, or from all, to a host.
type Trouble struct {
	From     int32  // 0 for every machine
	To       string // a host, a machine, "provider" for all of them, "" for everything
	At, Ends time.Time
	Err      error
}

func (t Trouble) stops(from int32, to string, now time.Time) bool {
	return (t.From == 0 || t.From == from) && !now.Before(t.At) && now.Before(t.Ends) &&
		(t.To == "" || t.To == to || t.To == "provider" && slices.Contains(providers, to))
}

// Chat is one conversation as its agent has it, and what it remembers of its last answer.
type Chat struct {
	w       *World
	client  *http.Client
	url     string // the door that the agent was pointed at
	from    int32  // the machine that it runs on
	name    string
	model   string
	headers []string
	pin     string
	was     string
	last    time.Time
	dial    func(ctx context.Context, network, address string) (net.Conn, error)
	socket  *websocket.Conn // Codex keeps one for a chat
	// reach says whether a machine's accounts can be reached from here, all through a stretch of time.
	reach func(machine int32, from, to time.Time) bool
	// away says whether anything on a turn's way was closed in a stretch of time, and whether it is closed still.
	away func(from, to time.Time) (ever, still bool)
}

// Answered is what an agent gets for one turn, and by whom the provider's books say that it was answered.
type Answered struct {
	Code   int
	Body   string
	Header http.Header
	Err    error
	Took   time.Duration
	By     string // the account whose answer began
	Whole  bool
}

func body(model, session, id string) string {
	if strings.HasPrefix(model, "gpt") {
		return fmt.Sprintf(`{"model":%q,"stream":true,"store":false,"instructions":"x","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}]}`, model, id)
	}
	return fmt.Sprintf(`{"model":%q,"max_tokens":32,"stream":true,"messages":[{"role":"user","content":%q}]}`, model, id)
}

// Turn sends the chat's next turn and judges what came of it.
func (c *Chat) Turn(ctx context.Context) Answered {
	id := c.w.nextTurn(c.name)
	path, agent := "/v1/messages", "claude"
	if strings.HasPrefix(c.model, "gpt") {
		path, agent = "/v1/responses", "codex"
	}
	sent := body(c.model, c.name, id)
	if t := c.w.tape; t != nil {
		t.mu.Lock()
		t.sent = []byte(sent)
		t.mu.Unlock()
	}
	began := time.Now()
	before := c.able(began, began)
	req, _ := http.NewRequestWithContext(ctx, "POST", c.url+path, strings.NewReader(sent))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Subrouter-Agent", agent)
	req.Header.Set("X-Subrouter-Session", c.name)
	req.Header.Set("Anthropic-Version", "2023-06-01")
	req.Header.Set("X-Subrouter-Made-Up", "1") // no list of names can know this one
	req.Header.Set("X-User-Email", "somebody@example.com")
	if c.pin != "" {
		req.Header.Set("X-Subrouter-Account-ID", c.pin)
	}
	for i := 0; i+1 < len(c.headers); i += 2 {
		req.Header.Set(c.headers[i], c.headers[i+1])
	}
	a := Answered{}
	r, err := c.client.Do(req)
	if a.Err = err; err == nil {
		got, readErr := io.ReadAll(r.Body)
		r.Body.Close()
		a.Code, a.Body, a.Header, a.Err = r.StatusCode, string(got), r.Header, readErr
		a.Whole = readErr == nil && (strings.HasSuffix(a.Body, "{\"type\":\"message_stop\"}\n\n") || strings.Contains(a.Body, `"response.completed"`))
	}
	a.Took = time.Since(began)
	c.w.tape.line("turn %s %s -> %s%s", c.name, c.model, a.said(), joined(a.notes()))
	if ctx.Err() == nil {
		c.w.judged(c, id, &a, before, began)
	}
	return a
}

// SocketTurn sends the chat's next turn on Codex's WebSocket. A socket that is closed before the answer began is opened
// again and the turn sent again, as Codex does.
func (c *Chat) SocketTurn() Answered {
	id := c.w.nextTurn(c.name)
	began := time.Now()
	before := c.able(began, began)
	var a Answered
	for try := 0; try < 4; try++ {
		if a = c.socketTry(id); a.Code != 0 || a.Body != "" {
			break
		}
	}
	a.Took = time.Since(began)
	c.w.tape.line("socket turn %s -> %s", c.name, a.said())
	c.w.judged(c, id, &a, before, began)
	return a
}

func (c *Chat) socketTry(id string) (a Answered) {
	if c.socket == nil {
		dialer := websocket.Dialer{NetDialContext: c.dial, HandshakeTimeout: 30 * time.Second}
		h := http.Header{"X-Subrouter-Agent": {"codex"}, "X-Subrouter-Session": {c.name}, "X-Subrouter-Made-Up": {"1"}, "Openai-Beta": {"responses_websockets=2026-02-06"}}
		s, r, err := dialer.Dial(strings.Replace(c.url, "http", "ws", 1)+"/v1/responses", h)
		if err != nil {
			a.Err = err
			if r != nil {
				b, _ := io.ReadAll(r.Body)
				a.Code, a.Header, a.Body = r.StatusCode, r.Header, string(b)
			}
			c.w.tape.line("socket %s -> refused: %d%s", c.name, a.Code, joined(a.notes()))
			return a
		}
		c.socket = s
		c.w.tape.line("socket %s opens", c.name)
	}
	sent := strings.Replace(body(c.model, c.name, id), "{", `{"type":"response.create",`, 1)
	if a.Err = c.socket.WriteMessage(websocket.TextMessage, []byte(sent)); a.Err == nil {
		_ = c.socket.SetReadDeadline(time.Now().Add(holds + 2*time.Minute))
		for {
			_, m, err := c.socket.ReadMessage()
			if a.Err = err; err != nil {
				break
			}
			a.Body += string(m) + "\n"
			var e struct {
				Type   string
				Status int
			}
			_ = json.Unmarshal(m, &e)
			if e.Type == "response.completed" {
				a.Code, a.Whole = 200, true
				return a
			}
			if e.Type == "error" || e.Type == "response.failed" {
				a.Code = max(e.Status, 500)
				if e.Status == 429 {
					a.Code = 429
				}
				return a
			}
		}
	}
	c.w.tape.line("socket %s closes: %v", c.name, a.Err)
	c.socket.Close()
	c.socket = nil
	if a.Body != "" {
		a.Code = 200 // it had begun
	}
	return a
}

// nextTurn names a turn. No two of one world have one name.
func (w *World) nextTurn(chat string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.turns[chat]++
	return fmt.Sprintf("turn-%s-%d", chat, w.turns[chat])
}

// ask sends a small request, and writes on the tape what came back.
func (c *Chat) ask(method, path string, headers ...string) (int, string) {
	req, _ := http.NewRequest(method, c.url+path, strings.NewReader(""))
	if method == "POST" {
		req, _ = http.NewRequest(method, c.url+path, strings.NewReader(body(c.model, c.name, "a count")))
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(headers); i += 2 {
		if headers[i+1] != "" {
			req.Header.Set(headers[i], headers[i+1])
		}
	}
	r, err := c.client.Do(req)
	if err != nil {
		c.w.tape.line("%s %s -> no answer", method, path)
		return 0, ""
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	said := fmt.Sprintf("%.160q", strings.TrimSpace(string(b)))
	if json.Valid(b) {
		said = "JSON"
	}
	c.w.tape.line("%s %s -> %d %s", method, path, r.StatusCode, said)
	return r.StatusCode, string(b)
}

// able is the accounts that can answer this chat, by the providers' books, reachable all through a stretch of time.
func (c *Chat) able(from, to time.Time) []string {
	c.w.mu.Lock()
	defer c.w.mu.Unlock()
	var out []string
	for _, a := range c.w.accounts {
		if a.Codex == strings.HasPrefix(c.model, "gpt") && a.can(c.model, to) && (c.reach == nil || c.reach(a.machine, from, to)) {
			out = append(out, a.Name)
		}
	}
	return out
}

func (a *Answered) said() string {
	if a.Code == 0 {
		return "no answer"
	}
	if _, after, ok := strings.Cut(a.Body, "hello from "); ok {
		who, _, _ := strings.Cut(after, `"`)
		if !a.Whole {
			who += ", CUT"
		}
		return fmt.Sprintf("%d hello from %s", a.Code, who)
	}
	var e struct {
		Error struct{ Type, Message string }
	}
	if json.Unmarshal([]byte(a.Body), &e) == nil && e.Error.Type != "" {
		return fmt.Sprintf("%d %s: %s", a.Code, e.Error.Type, e.Error.Message)
	}
	return fmt.Sprintf("%d %.300q", a.Code, strings.TrimSpace(a.Body))
}

func (a *Answered) notes() []string {
	var notes []string
	for k, v := range a.Header {
		if k = strings.ToLower(k); strings.HasPrefix(k, "x-subrouter") || k == "retry-after" {
			notes = append(notes, k+" "+v[0])
		}
	}
	slices.Sort(notes)
	return notes
}

// books is what the provider has written down for an account.
func (w *World) books(name string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	a := w.account(name)
	return fmt.Sprintf("%s has used %.1f%% of its week, %.1f%% of its five hours, %.1f%% of its Fable", name, a.Week, a.Five, a.Fable)
}

// The statuses that Claude Code and Codex try again by themselves.
var triedAgain = []int{429, 500, 502, 503, 504, 529}

const (
	holds  = 8 * time.Minute  // how long a turn waits out an outage
	warmth = 55 * time.Minute // a chat's cache is warm for an hour, less what a turn may take
)

// judged holds one turn against the promises. Everything it uses is what the agent got or what the providers wrote down.
func (w *World) judged(c *Chat, id string, a *Answered, before []string, began time.Time) {
	now := time.Now()
	after := c.able(began, now)
	var able []string // could answer it from its beginning to its end
	for _, name := range before {
		if slices.Contains(after, name) {
			able = append(able, name)
		}
	}
	away, still := false, false
	if c.away != nil {
		away, still = c.away(began, now)
	}
	w.mu.Lock()
	model, failed, leftBy := "", 0, false
	for _, s := range w.calls {
		if s.Turn != id {
			continue
		}
		switch s.Kind {
		case "begun":
			a.By, model = s.Account, s.Model
		case "fault":
			failed++
		}
		leftBy = leftBy || s.Account == c.was && s.Kind != "begun" && s.Kind != "fault"
	}
	w.mu.Unlock()
	broke := func(promise, format string, args ...any) {
		w.judge.broke(promise, "%s, %s at %s: %s", id, c.model, now.UTC().Format("Mon 15:04:05"), fmt.Sprintf(format, args...))
	}
	if c.was != "" && a.By != "" && a.By != c.was && slices.Contains(able, c.was) && !leftBy && failed < 3 && began.Sub(c.last) < warmth && c.pin == "" {
		broke(warmChatStays, "went from %s to %s, %v after its last answer, by the books %s", c.was, a.By, began.Sub(c.last).Round(time.Second), w.books(c.was))
	}
	if a.Code != 200 && len(able) > 0 && c.pin == "" {
		switch {
		case !away && failed <= 1:
			broke(servedWhileAnyoneCan, "%s though %s can", a.said(), strings.Join(able, " and "))
		case away && !still && a.Took < holds-time.Minute:
			broke(outageWaitedOut, "%s after %v, and the outage was over", a.said(), a.Took.Round(time.Second))
		case away && still && a.Took < holds-time.Minute:
			broke(outageWaitedOut, "%s after %v, in the middle of an outage", a.said(), a.Took.Round(time.Second))
		}
	}
	if a.Took > holds+time.Minute {
		broke(outageWaitedOut, "it took %v", a.Took.Round(time.Second))
	}
	if a.Code != 200 && a.Code != 0 && !slices.Contains(triedAgain, a.Code) && c.pin == "" {
		broke(outageWaitedOut, "%s, which no agent tries again (%v)", a.said(), a.Err)
	}
	if wait, _ := strconv.Atoi(a.Header.Get("Retry-After")); wait > 60 && c.pin == "" {
		broke(outageWaitedOut, "it is told to wait %d seconds", wait)
	}
	w.mu.Lock()
	cut := w.cut[id]
	w.mu.Unlock()
	switch {
	case a.Code == 200 && a.By == "" && failed == 0:
		broke(answerWhole, "answered, and no provider was asked")
	case a.By != "" && a.Code != 200:
		broke(answerWhole, "%s, though %s answered it", a.said(), a.By)
	case a.By != "" && !a.Whole && !cut:
		broke(answerWhole, "it was cut, and %s sent all of it", a.By)
	}
	if a.By != "" && strings.Contains(c.model, "fable") && !strings.Contains(model, "fable") && len(able) > 0 {
		broke(fableLast, "answered by %s though %s has Fable", model, strings.Join(able, " and "))
	}
	if a.By != "" && a.Whole {
		c.was, c.last = a.By, now
	}
}

//go:build edge

package edge

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"regexp"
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
	Slow     time.Duration // the way is open, and a kilobyte takes this long
}

func (t Trouble) slow(from int32, to string, now time.Time) bool {
	open := t
	open.Slow = 0
	return t.Slow > 0 && open.stops(from, to, now)
}

func (t Trouble) stops(from int32, to string, now time.Time) bool {
	return t.Slow == 0 && (t.From == 0 || t.From == from) && !now.Before(t.At) && now.Before(t.Ends) &&
		(t.To == "" || t.To == to || t.To == "provider" && slices.Contains(providers, to))
}

// atOnce is how many turns an account runs side by side. One more waits, for inLine at the most. An account of another machine
// lends it sooner.
const (
	atOnce = 6
	inLine = 2 * time.Minute
)

// look sees whether the chat's account can take one more turn now.
func (c *Chat) look() {
	c.w.mu.Lock()
	defer c.w.mu.Unlock()
	home := c.w.account(c.was)
	c.inLine = home != nil && home.running >= atOnce
	if c.crowded = c.inLine && c.from != nil && home.machine != c.from.id; home != nil {
		home.turned = time.Now()
	}
}

// Chat is one conversation as its agent has it, and what it remembers of its last answer.
type Chat struct {
	w          *World
	client     *http.Client
	url        string   // the door that the agent was pointed at
	from       *Machine // that it runs on, nil beside a real process
	name       string
	session    string // whose subagent it is
	model      string
	headers    []string
	pin        string
	was        string
	lent       string               // the account that it was lent from for a turn, and goes back to
	putOffBy   string               // the last account that has put one of its turns off
	on         map[string]time.Time // when each account answered it last
	last       time.Time
	dial       func(ctx context.Context, network, address string) (net.Conn, error)
	socket     *websocket.Conn // Codex keeps one for a chat
	sockets    bool
	turnedAway bool           // refused since its last answer, while its account could not serve it
	inLine     bool           // its account ran as many turns as it may when the last one began
	crowded    bool           // the same on another machine, which lends the next to another account
	reopened   bool           // the last turn found its socket dead
	long       int            // bytes of history in its next turn
	past       []string       // long parts of it from earlier turns. The whole chat goes with each turn, as after a pause
	short      bool           // it asks for the prompt cache of five minutes, as Claude Code does without a subscription
	compacts   bool           // its next turns are Codex\'s compaction, which sends the whole chat
	aside      bool           // not a turn of the chat itself, so it may go to any account
	heard      map[int32]bool // the machines that had a turn of it: those that it ran on, and those that answered
	busy       int            // its turns that are under way
	gone       bool           // its agent has just closed its socket itself
	plain      bool           // its agent asks the provider itself, so nothing that is for subrouter goes along
	wrong      time.Time      // when the daemon last named another account for it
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

// cache is how long after its last answer the chat's prompt is cached.
func (c *Chat) cache() time.Duration {
	if c.short {
		return 5 * time.Minute
	}
	return time.Hour
}

func body(model, session, id string) string {
	if strings.HasPrefix(model, "gpt") {
		return fmt.Sprintf(`{"model":%q,"stream":true,"store":false,"instructions":"x","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}]}`, model, id)
	}
	return fmt.Sprintf(`{"model":%q,"max_tokens":32,"stream":true,"messages":[{"role":"user","content":%q}]}`, model, id)
}

// picture is so many bytes that nothing makes small. No two are alike, and no random number of the world is drawn for it.
func picture(name string, size int) string {
	sum := sha256.Sum256([]byte(name))
	raw, noise := make([]byte, size*3/4), rand.New(rand.NewPCG(binary.BigEndian.Uint64(sum[:]), 1))
	for i := range raw {
		raw[i] = byte(noise.Uint32())
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// sees is a picture in the chat, which each later turn carries too. An agent drops the oldest ones.
func (c *Chat) sees(size int) {
	c.past = append(c.past[max(0, len(c.past)-3):], picture(fmt.Sprint(c.name, " ", c.w.pictures.Add(1)), size))
}

// Turn sends the chat's next turn and judges what came of it.
func (c *Chat) Turn(ctx context.Context) Answered {
	c.busy++
	defer func() { c.busy-- }()
	id := c.w.nextTurn(c.name)
	path, agent := "/v1/messages", "claude"
	if strings.HasPrefix(c.model, "gpt") {
		path, agent = "/v1/responses", "codex"
		if c.compacts {
			path += "/compact"
		}
	}
	sent := body(c.model, c.name, id+strings.Repeat(" word", c.long/5))
	if len(c.past) > 0 && path == "/v1/messages" {
		sent = strings.Replace(sent, `"messages":[`, `"messages":[{"role":"user","content":"`+strings.Join(c.past, `"},{"role":"user","content":"`)+`"},`, 1)
	}
	if c.short {
		sent = strings.Replace(sent, "{", `{"system":[{"type":"text","text":"x","cache_control":{"type":"ephemeral"}}],`, 1)
	}
	shown := !strings.HasPrefix(c.name, background)
	if t := c.w.tape; t != nil && shown {
		t.mu.Lock()
		t.sent = []byte(sent)
		t.mu.Unlock()
	}
	began, slept := time.Now(), c.slept()
	before := c.able(began, began)
	c.look()
	waits := ctx
	if c.from != nil && c.from.tunnel { // nothing on that machine notices a dead path before Claude Code itself does, by its default
		var stop func()
		waits, stop = context.WithTimeout(ctx, 10*time.Minute)
		defer stop()
	}
	req, _ := http.NewRequestWithContext(waits, "POST", c.url+path, strings.NewReader(sent))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Anthropic-Version", "2023-06-01")
	if !c.plain {
		req.Header.Set("X-Subrouter-Agent", agent)
		if c.name != "" {
			req.Header.Set("X-Subrouter-Session", cmp.Or(c.session, c.name))
		}
		req.Header.Set("X-Subrouter-Made-Up", "1") // no list of names can know this one
		req.Header.Set("X-User-Email", "somebody@example.com")
	}
	if c.pin != "" {
		req.Header.Set("X-Subrouter-Account-ID", c.pin)
	}
	for i := 0; i+1 < len(c.headers); i += 2 {
		req.Header.Set(c.headers[i], c.headers[i+1])
	}
	c.w.sends(id, c, req, sent)
	a := Answered{}
	r, err := c.client.Do(req)
	if a.Err = err; err == nil {
		got, readErr := io.ReadAll(r.Body)
		r.Body.Close()
		a.Code, a.Body, a.Header, a.Err = r.StatusCode, string(got), r.Header, readErr
		a.Whole = readErr == nil && (strings.HasSuffix(a.Body, "{\"type\":\"message_stop\"}\n\n") || strings.Contains(a.Body, `"response.completed"`))
	}
	if ctx.Err() != nil {
		c.w.mu.Lock()
		c.w.left[id] = time.Now()
		c.w.mu.Unlock()
	}
	a.Took = time.Since(began) - (c.slept() - slept)
	if shown {
		c.w.tape.line("turn %s %s -> %s%s", c.name, c.model, a.said(), joined(a.notes()))
	}
	if ctx.Err() == nil {
		c.w.judged(c, id, &a, before, began)
	}
	return a
}

// small is one of the little requests that Claude Code sends beside a chat, for a title or a summary, on a small model.
func (c *Chat) small() {
	other := *c
	other.model, other.aside = haiku, true
	other.turn()
}

// SocketTurn sends the chat's next turn on Codex's WebSocket. A socket that is closed before the answer began is opened
// again and the turn sent again, as Codex does.
func (c *Chat) SocketTurn() Answered {
	c.sockets = true
	c.busy++
	defer func() { c.busy-- }()
	id := c.w.nextTurn(c.name)
	began, slept := time.Now(), c.slept()
	before := c.able(began, began)
	c.look()
	var a Answered
	for try := 0; try < 4; try++ {
		if c.reopened = try > 0; try > 0 { // now it is Codex that sends it again
			id = c.w.nextTurn(c.name)
		}
		if a = c.socketTry(id); a.Code != 0 || a.Body != "" {
			break
		}
	}
	a.Took = time.Since(began) - (c.slept() - slept)
	c.w.tape.line("socket turn %s -> %s", c.name, a.said())
	c.w.judged(c, id, &a, before, began)
	return a
}

func (c *Chat) socketTry(id string) (a Answered) {
	if c.socket == nil {
		dialer := websocket.Dialer{NetDialContext: c.dial, HandshakeTimeout: 30 * time.Second}
		h := http.Header{"X-Subrouter-Agent": {"codex"}, "X-Subrouter-Session": {c.name}, "X-Subrouter-Made-Up": {"1"}, "Openai-Beta": {"responses_websockets=2026-02-06"}}
		if c.pin != "" {
			h.Set("X-Subrouter-Account-ID", c.pin)
		}
		for i := 0; i+1 < len(c.headers); i += 2 {
			h.Set(c.headers[i], c.headers[i+1])
		}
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
	sentAt := time.Now()
	sent := strings.Replace(body(c.model, c.name, id+strings.Repeat(" word", c.long/5)), "{", `{"type":"response.create",`, 1)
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
				Error  struct{ Code string }
			}
			if _ = json.Unmarshal(m, &e); e.Error.Code == "websocket_connection_limit_reached" {
				a.Body, a.Err = "", errors.New("its hour is over")
				break
			}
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
	if c.from != nil && !a.over() && !c.gone {
		c.w.mu.Lock()
		began := slices.ContainsFunc(c.w.calls, func(s Call) bool { return s.Turn == id && s.Kind == "begun" })
		cut := c.w.cut[id]
		c.w.mu.Unlock()
		if ever, _ := c.from.lab.troubled(sentAt, time.Now()); began && !cut && !ever {
			c.w.judge.broke(answerWhole, "%s at %s: its socket was closed while the provider worked on it, though nothing was wrong: %v", id, time.Now().UTC().Format("Mon 15:04:05"), a.Err)
		}
	}
	c.socket.Close()
	c.socket = nil
	if !strings.Contains(a.Body, "output_text") {
		a.Body = "" // not a word of an answer, so Codex opens another socket and sends the turn again
	}
	if a.Body != "" {
		a.Code = 200 // it had begun
	}
	return a
}

// ends is an agent that has done its work and leaves.
func (c *Chat) ends() {
	if c.socket != nil {
		c.socket.Close()
		c.socket = nil
	}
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
	var can []*Account
	for _, a := range c.w.accounts {
		if a.Codex == strings.HasPrefix(c.model, "gpt") && a.can(c.model, to) && to.Sub(a.rolled) > settles && to.Sub(a.hasMoney) > 61*time.Minute {
			can = append(can, a)
		}
	}
	c.w.mu.Unlock()
	var out []string
	for _, a := range can {
		if c.from == nil || c.from.reaches(a.machine, from, to) {
			out = append(out, a.Name)
		}
	}
	return out
}

// over is whether an answer came to its end on a socket.
func (a *Answered) over() bool { return a.Whole }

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

var freesIn = regexp.MustCompile(`retry after (\d+)s`)

// ableAt is the accounts that will have room for a model at a later time, if nobody uses them until then. ended are those
// of them that will answer nobody, since their login has ended or is on hold and the program was told so.
func (w *World) ableAt(model string, then time.Time) (able, ended []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, a := range w.accounts {
		later := *a
		// To the last percent, since the program may count on that. Opus answers for Fable.
		later.roll(then)
		switch room := later.wall(model) == "" || strings.Contains(model, "fable") && later.wall(opus) == ""; {
		case a.Codex != strings.HasPrefix(model, "gpt") || !room:
		case a.told && (a.Dead || a.OnHold && !then.Before(a.expires)):
			ended = append(ended, a.Name)
		default:
			able = append(able, a.Name)
		}
	}
	return able, ended
}

// worthTheWait is whether somebody may still hope: a way to a provider was closed, a box with room is there, or a box is
// away and has not been for so long that nobody waits for it. What such a box has left, nobody can know. A chat waits for
// its own box until its cache is gone.
func (w *World) worthTheWait(c *Chat, began, now time.Time) bool {
	for _, to := range []string{"provider", "api.anthropic.com", "chatgpt.com"} {
		if !c.from.lab.open(c.from, to, began, now) {
			return true
		}
	}
	w.mu.Lock()
	room, started, home := map[int32]bool{}, c.from.since, w.account(c.was)
	for _, a := range w.accounts {
		if a.Codex == strings.HasPrefix(c.model, "gpt") && a.machine != c.from.id && c.from.uses(a.machine) {
			room[a.machine] = room[a.machine] || a.can(c.model, began) || a.can(c.model, now)
		}
	}
	w.mu.Unlock()
	for machine, has := range room {
		for _, at := range []time.Time{began, now} {
			since, gone := c.from.silentSince(machine, at)
			for _, anew := range []time.Time{started, c.from.onlineSince(at)} { // the quarter of an hour begins again
				if since.Before(anew) {
					since = anew
				}
			}
			if gone && (began.Sub(since) < patience+holds || home != nil && home.machine == machine && began.Sub(c.last) < c.cache()) || !gone && has {
				return true
			}
		}
	}
	return false
}

// elsewhere is the accounts with room on another box than the chat's own, if that one has not been silent for as long as this.
func (w *World) elsewhere(c *Chat, now time.Time, silent time.Duration) []string {
	w.mu.Lock()
	var can []*Account
	home := w.account(c.was)
	for _, a := range w.accounts {
		if a.Codex == home.Codex && a.machine != home.machine && a.machine != c.from.id && c.from.uses(a.machine) && w.hasRoom(a, c.model, now, c.name) != "" {
			can = append(can, a)
		}
	}
	w.mu.Unlock()
	var out []string
	for _, a := range can {
		if since, gone := c.from.silentSince(a.machine, now); !gone || now.Sub(since) < silent {
			out = append(out, a.Name)
		}
	}
	return out
}

// books is what the provider has written down for an account.
func (w *World) books(name string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	a := w.account(name)
	return fmt.Sprintf("%s has used %.1f%% of its week, %.1f%% of its five hours, %.1f%% of its Fable", name, a.Week, a.Five, a.Fable)
}

func by(w *World, name string) *Account {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.account(name)
}

func (w *World) allBooks(model string) string {
	var out []string
	for _, a := range w.accounts {
		if a.Codex == strings.HasPrefix(model, "gpt") {
			out = append(out, fmt.Sprintf("%s, until %s and %s", w.books(a.Name), a.WeekRolls.UTC().Format("Mon 15:04"), a.FiveRolls.UTC().Format("Mon 15:04")))
		}
	}
	return strings.Join(out, "; ")
}

// The statuses that Claude Code and Codex try again by themselves.
var triedAgain = []int{429, 500, 502, 503, 504, 529}

const (
	holds          = 8 * time.Minute  // how long a turn waits out an outage
	patience       = 15 * time.Minute // after so long nobody waits for a box that answers nothing but the chats that live there
	leaves         = 2 * time.Minute  // how long after its cache is gone a chat has left its silent box
	noticed        = 15 * time.Second // how long after a box is back the others have found out
	settles        = 2 * time.Minute  // how long after the roll of a limit nobody has to know of it yet
	waitsForAReset = 3 * time.Minute  // how long the chats of an account at its limit wait while its reset is claimed

	warmth = 55 * time.Minute // a chat's cache is warm for an hour, less what a turn may take
)

// machineOf is where an account lives.
func (w *World) machineOf(account string) int32 {
	w.mu.Lock()
	defer w.mu.Unlock()
	if a := w.account(account); a != nil {
		return a.machine
	}
	return 0
}

// paused is for how much of this time the account with the chat's cache put off every turn, or each account that could serve
// it, the one that did included.
func (w *World) paused(c *Chat, by string, began, now time.Time) time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	first := now
	if home := w.account(c.was); home != nil && c.pin == "" && began.Sub(c.last) < warmth && home.Pauses.After(began) {
		return min(home.Pauses.Sub(began), now.Sub(began)) // the chat waits for its cache, whoever else has room
	}
	for _, a := range w.accounts {
		free := *a
		free.Pauses = time.Time{}
		could := a.Name == by || c.pin == "" && a.Codex == strings.HasPrefix(c.model, "gpt") && free.can(c.model, now)
		if could && a.Pauses.Before(first) {
			first = a.Pauses
		}
	}
	return max(0, first.Sub(began))
}

// judged holds one turn against the promises. Everything it uses is what the agent got or what the providers wrote down.
// It may only watch: see Judge.
func (w *World) judged(c *Chat, id string, a *Answered, before []string, began time.Time) {
	now := time.Now()
	defer func() {
		if c.from != nil && a.By != "" {
			if c.heard == nil {
				c.heard = map[int32]bool{}
			}
			c.heard[c.from.id], c.heard[w.machineOf(a.By)] = true, true
		}
	}()
	after := c.able(began, now)
	var able []string // could answer it from its beginning to its end
	for _, name := range before {
		if slices.Contains(after, name) {
			able = append(able, name)
		}
	}
	var asked, putOff time.Time // when the account that answered got the turn, and when one that it may wait for first put it off
	w.mu.Lock()
	model, leftFor, failed, leftBy, busy, left := "", "", 0, false, false, 3 // after so many failures of the provider a chat may leave
	lent := false                                                            // its own account puts it off, and another one answers this turn and not the chat
	if strings.HasPrefix(c.model, "gpt") {
		left = 2
	}
	for _, s := range w.calls {
		if s.Turn != id {
			// Its agent had left before that answer came, so only the books know when the chat left, and why.
			sameChat := !s.At.Before(c.last) && strings.TrimRight(s.Turn, "0123456789") == strings.TrimRight(id, "0123456789")
			if sameChat && s.Kind == "begun" {
				if leftFor = ""; slices.Contains(s.Full, c.was) {
					leftFor = s.Account
				}
			}
			continue
		}
		switch s.Kind {
		case "begun":
			a.By, model, asked = s.Account, s.Model, s.At
		case "fault":
			failed++
		}
		if s.Kind == "fault" || s.Kind == "busy" {
			left--
		}
		if s.Kind == "shed" { // it was asked, and has put this very turn off
			able = slices.DeleteFunc(able, func(name string) bool { return name == s.Account })
			c.putOffBy, lent = s.Account, lent || s.Account == c.was
			if putOff.IsZero() && (s.Account == c.was || len(able) == 0) {
				putOff = s.At
			}
		}
		busy = busy || s.Kind == "busy"
		leftBy = leftBy || s.Account == c.was && s.Kind != "begun" && s.Kind != "fault"
	}
	leftBy = leftBy || leftFor != "" && leftFor == a.By
	lasted := w.lasted[id] + w.slowRenewal
	if server := w.account(a.By); server != nil && slices.ContainsFunc(server.claims, func(c Ask) bool { return c.atLimit && c.at.After(began.Add(-waitsForAReset)) }) {
		lasted += waitsForAReset
	}
	cut, home, blamed := w.cut[id], w.account(c.was), w.blamed[id]
	lender := w.account(c.lent)
	lentStill := lender != nil && began.Before(lender.Pauses)
	couldStay := home != nil && home.can(c.model, began) && home.can(c.model, now) && began.Sub(home.rolled) > settles
	if server := w.account(a.By); couldStay && home.pastPlan(c.model, began) {
		couldStay = server == nil || server.pastPlan(c.model, asked) // it goes on with credits there, and leaves them for a plan
	}
	w.mu.Unlock()
	broke := func(promise, format string, args ...any) {
		if w.table && promise != answerWhole {
			return
		}
		if c.from != nil && c.from.tunnel && a.Code == 0 && promise != warmChatStays {
			return // the box was away, and only the agent itself can try again
		}
		on := ""
		if c.from != nil {
			on = c.from.lab.whoRuns()
		}
		w.judge.broke(promise, "%s, %s at %s: %s%s", id, c.model, now.UTC().Format("Mon 15:04:05"), on, fmt.Sprintf(format, args...))
	}
	// Where something was closed on the turn's way: anything at all, and the way to the box that holds its account.
	away, still := false, false
	var boxSilent time.Duration
	back := false // before the turn went to whoever answered it
	if c.from != nil {
		away, still = c.from.lab.troubled(began, now)
		if home != nil && home.machine != c.from.id {
			if since, gone := c.from.silentSince(home.machine, began); gone {
				boxSilent = now.Sub(since)
				// A chat that is taken from a box which has been back for a while has another reason to go. In world 19 of a-box
				// it was chance whether that hit a turn that had waited for the box or the next one (2026-12-23).
				_, before := c.from.silentSince(home.machine, asked.Add(-noticed))
				_, then := c.from.silentSince(home.machine, asked)
				back = !asked.IsZero() && !before && !then
			}
		}
	}
	if c.from != nil && !c.from.lab.open(c.from, c.from.name, began, now) {
		return // its own machine's daemon or relay was not there
	}
	if c.from != nil && c.from.full.Load() && strings.Contains(a.Body, "no space left on device") {
		return // a login that cannot be written down is not renewed, and the refusal says so
	}
	if blamed != 0 {
		if a.Code != blamed {
			broke(answerWhole, "its provider refused what it asked for with a %d, and it hears %s", blamed, a.said())
		}
		return
	}
	if strings.Contains(a.Body, "the box failed during this turn") {
		return // the box may have run it, so its agent sends it again
	}
	if strings.Contains(a.Body, "subrouter is restarting") {
		return // a turn that was stuck at a deploy is given back after five minutes: PATCHES §151.3
	}
	if c.sockets && (failed > 0 || away) && a.Code != 200 {
		c.turnedAway = c.turnedAway || !couldStay
		return // Codex opens another socket by itself, five times over
	}
	w.mu.Lock()
	w.judges++
	w.mu.Unlock()
	warm := c.was != "" && !c.aside && c.name != "" && began.Sub(c.last) < min(warmth, c.cache()) && c.pin == ""
	moved := warm && a.By != "" && a.By != c.was && couldStay && !leftBy && !c.crowded && left > 0 && a.By != c.lent && !c.turnedAway
	gone := asked.Sub(c.last) > c.cache()-10*time.Second // its cache was, when another account got the turn: it had waited for that
	switch {
	case moved && boxSilent > 0 && !c.heard[c.from.id] && !c.heard[w.machineOf(a.By)]:
		// Somebody goes on with it on another machine while its box is silent. Nobody who answers can know that it is warm.
	case moved && boxSilent > 0 && !back && asked.Sub(c.last) < c.cache()-time.Minute:
		broke(silentBox, "went from %s to %s %v after its last answer, though its box had said nothing for only %v", c.was, a.By, asked.Sub(c.last).Round(time.Second), boxSilent.Round(time.Second))
	case moved && (boxSilent == 0 && !gone || back && asked.Sub(c.last) < c.cache()-time.Minute):
		how := ""
		switch {
		case a.By == c.putOffBy:
			how = ", which had put it off before"
		case lentStill:
			how = ", the next one that it is lent to while its own account pauses"
		}
		broke(warmChatStays, "went from %s to %s%s, %v after its last answer, by the books %s", c.was, a.By, how, began.Sub(c.last).Round(time.Second), w.books(c.was))
	}
	// A turn that another machine may be running is for its agent alone to send again.
	mayRun := a.By != "" && a.Code != 200 && away && by(w, a.By) != nil && c.from != nil && by(w, a.By).machine != c.from.id
	lives := c.was != "" && c.name != "" && c.pin == ""
	waitsForItsBox := mayRun || lives && boxSilent > 0 && now.Sub(c.last) < c.cache()+leaves
	if a.Code != 200 && len(able) > 0 && c.pin == "" && !waitsForItsBox && !busy && !(cut && a.By != "") {
		switch {
		case boxSilent > 0:
			switch there, silent := w.elsewhere(c, now, 0), w.elsewhere(c, now, patience+leaves); {
			case boxSilent < leaves+holds: // the turn may have been on its way when the box fell silent
			case len(there) > 0:
				broke(silentBox, "its cache there has been gone for %d minutes, and it still waits though %s has room on another one", int((now.Sub(c.last) - c.cache()).Minutes()), strings.Join(there, " and "))
			case len(silent) == 0:
				broke(silentBox, "its cache there has been gone for %d minutes, no other box has room, and it still waits though %s has room", int((now.Sub(c.last) - c.cache()).Minutes()), strings.Join(able, " and "))
			}
		case !away && failed <= 1:
			broke(servedWhileAnyoneCan, "%s though %s can", a.said(), strings.Join(able, " and "))
		case away && !still && a.Took < holds-time.Minute:
			broke(outageWaitedOut, "%s after %v, and the outage was over", a.said(), a.Took.Round(time.Second))
		case away && still && a.Took < holds-time.Minute:
			broke(outageWaitedOut, "%s after %v, in the middle of an outage", a.said(), a.Took.Round(time.Second))
		}
	}
	if a.Code != 200 && len(able) == 0 && c.pin == "" && c.from != nil && !away && !c.from.tunnel {
		if saved := w.saved(c, now); saved != "" {
			broke(servedWhileAnyoneCan, "%s, and %s", a.said(), saved)
		}
	}
	if a.Code != 200 && a.Took > 3*time.Minute && len(able) == 0 && c.pin == "" && c.from != nil && !w.worthTheWait(c, began, now) &&
		!(c.name == "" && began.Sub(c.last) < time.Hour) { // the box that waits knows it by an ID that it has made up
		broke(silentBox, "it waited %v for this refusal, though nobody who had room was there or expected back: %s", a.Took.Round(time.Second), a.said())
	}
	if c.sockets && c.from != nil {
		lasted += c.from.lab.stalled(c.from.id, began, now) // a socket can't be sent again, and nobody can ask for its turn
	}
	waited := w.paused(c, a.By, began, now)
	if !putOff.IsZero() { // for a minute, and for the front's last pause
		waited = max(waited, min(cmp.Or(asked, now).Sub(putOff), 90*time.Second))
	}
	lasted += waited
	most := 20 * time.Second
	if c.inLine {
		most = inLine
	}
	if still := a.Took - lasted; still > most && !away && failed == 0 && a.Code == 200 && !c.reopened && (c.from == nil || c.from.busyKeychain == 0) {
		broke(servedWhileAnyoneCan, "it stood still for %v though nothing was wrong", still.Round(time.Second))
	}
	if a.Took > holds+150*time.Second { // two of them for a connection on which nothing comes back
		broke(outageWaitedOut, "it took %v", a.Took.Round(time.Second))
	}
	if a.Code != 200 && a.Code != 0 && !slices.Contains(triedAgain, a.Code) && c.pin == "" {
		broke(outageWaitedOut, "%s, which no agent tries again (%v)", a.said(), a.Err)
	}
	if wait, _ := strconv.Atoi(a.Header.Get("Retry-After")); wait > 60 && c.pin == "" {
		broke(outageWaitedOut, "it is told to wait %d seconds", wait)
	}
	if failed == 0 && !busy && !away && c.pin == "" && c.from != nil && began.Sub(c.from.since) > looksAgain {
		w.mu.Lock()
		why := ""
		if i := slices.IndexFunc(w.calls, func(s Call) bool { return s.Turn == id && s.Kind == "begun" }); i >= 0 {
			why = w.paidTooSoon(c.model, w.calls[i], able, asked)
		}
		w.mu.Unlock()
		if why != "" {
			broke(paidLast, "%s", why)
		}
	}
	w.mu.Lock()
	server := w.account(a.By)
	pauses := warm && home != nil && began.Before(home.Pauses)
	lent = lent || pauses
	pinnedOnly, kept := server != nil && server.PinnedOnly, server != nil && server.Keeps > 0 && server.Week > 100-server.Keeps+2+w.underWay(server) && server.WeekRolls.Sub(now) > day
	// The answer came from another machine, or this one's way to the providers was cut under it.
	wayCut := server != nil && c.from != nil && (server.machine != c.from.id || w.lost(c.from.id, began))
	w.mu.Unlock()
	switch {
	case a.Code == 200 && a.By == "" && failed == 0 && !busy:
		broke(answerWhole, "answered, and no provider was asked")
	case a.By != "" && a.Code != 200 && !mayRun && !cut:
		broke(answerWhole, "%s, though %s answered it", a.said(), a.By)
	case a.By != "" && !a.Whole && away && a.Err != nil && wayCut:
		// Its agent sees that (world 46 of a-box, 2026-12-29).
	case a.By != "" && !a.Whole && !cut && !mayRun:
		broke(answerWhole, "it was cut, and %s sent all of it", a.By)
	}
	if failed := strings.Contains(a.Body, `"type":"error"`) || strings.Contains(a.Body, `"type":"response.failed"`); a.By != "" && !a.Whole && a.Err == nil && a.Code == 200 && !failed {
		broke(answerWhole, "it stopped in the middle and looks finished")
	}
	if strings.Count(a.Body, "hello from") > 1 {
		broke(answerWhole, "its text came twice")
	}
	if c.pin != "" && a.By != "" && a.By != c.pin && !strings.HasPrefix(c.pin, "codex-owner-") { // that is one of OpenAI by its name inside
		broke(pinServedOrRefused, "answered by %s", a.By)
	}
	if c.pin == "" && pinnedOnly {
		broke(pinnedOnlyUntouched, "answered by %s, which is kept for pinned sessions", a.By)
	}
	if c.pin == "" && kept {
		broke(holdoutKept, "answered by %s: %s", a.By, w.books(a.By))
	}
	// A daemon that has started anew since may not know where the chat was.
	leftIt := lives && !c.aside && a.By != c.was && couldStay && !leftBy && boxSilent > leaves+holds && !c.from.since.After(c.last)
	if (moved || leftIt) && server != nil && c.from != nil && server.machine == c.from.id && home.machine != c.from.id &&
		asked.Sub(c.from.onlineSince(asked)) > time.Minute { // until then nobody here has read what the others' accounts have left
		for _, name := range w.elsewhere(c, asked, patience-time.Minute) {
			broke(silentBox, "went from %s to this machine's own %s, though %s has room on another box", c.was, a.By, name)
		}
	}
	if said := freesIn.FindStringSubmatch(a.Body); said != nil && c.pin == "" && c.from != nil && !away {
		n, _ := strconv.Atoi(said[1])
		switch able, ended := w.ableAt(c.model, now.Add(time.Duration(n)*time.Second+time.Minute)); {
		case len(able) > 0:
		case len(ended) > 0:
			broke(refusalNamesAll, "it promises %s, whose login no longer works, and it was told so: %s", strings.Join(ended, " and "), a.said())
		default:
			broke(refusalNamesAll, "it names a time at which no account is free either: %s. By the books %s", a.said(), w.allBooks(c.model))
		}
	}
	if c.from != nil && !away && server != nil && a.By != c.was && a.By != c.lent && !lent && c.pin == "" && !c.aside && !c.crowded && failed == 0 && !busy && model == c.model && began.Sub(c.from.since) > settles &&
		!(c.name == "" && began.Sub(c.on[a.By]) < time.Hour) { // a script that names no session is one to each machine that serves it
		w.mu.Lock()
		promise, passed := weekSpentToTheEnd, ""
		if w.judgesChoice != nil {
			promise, passed = w.judgesChoice(c, server, able, asked)
		} else {
			passed = w.passedOver(c, server, able, began)
		}
		if named := w.begunElsewhere(c, server, able); named != "" {
			promise, passed = beginsWhereNamed, named
		}
		w.mu.Unlock()
		if passed != "" {
			broke(promise, "it goes to %s, %s", a.By, passed)
		}
	}
	forked := slices.Contains(c.headers, "fork") && a.By == c.was // it begins with what its chat has in the cache there
	if a.By != "" && strings.Contains(c.model, "fable") && !strings.Contains(model, "fable") && len(able) > 0 && !forked {
		broke(fableLast, "answered by %s though %s has Fable", model, strings.Join(able, " and "))
	}
	switch {
	case a.By != "" && a.Whole:
		switch {
		case leftBy || boxSilent > 0 || c.crowded || pauses && a.By != c.was:
			c.lent = c.was
		case !lentStill: // it goes back when its account takes turns again
			c.lent = ""
		}
		c.was, c.last, c.turnedAway = a.By, now, false
		if c.on == nil {
			c.on = map[string]time.Time{}
		}
		c.on[a.By] = now
	case a.Code != 200 && !couldStay:
		c.turnedAway = true
	}
}

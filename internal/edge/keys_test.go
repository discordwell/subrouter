//go:build edge

package edge

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	providerTable "github.com/discordwell/subrouter/internal/providers"
)

func init() { scenarios = append(scenarios, keys...) }

// A vendor takes a key. Its line is what somebody who adds a provider writes here (docs/provider-adapters.md).
type vendor struct {
	name  string   // as sr add-key --provider takes it
	door  string   // where a client of this machine sends a turn
	lands string   // where the vendor's own documents have that turn
	model string   //
	spent []string // status and error when a key has no money or no plan left
	own   string   // the same for a request that is at fault itself, where that could be taken for it. "": a plain 400
}

// The words are from the vendors' pages on errors, read on 2026-12-29, but for those of Grok and OpenCode Zen, which are from memory.
var vendors = []vendor{
	{"openrouter", "openrouter/v1/chat/completions", "openrouter.ai/api/v1/chat/completions", "anthropic/claude-opus-5",
		[]string{`402 {"error":{"code":402,"message":"Your account or API key has insufficient credits. Add more credits and retry the request."}}`,
			`403 {"error":{"code":403,"message":"Budget limit exceeded (weekly limit).","metadata":{"limit_source":"openrouter_key_limit"}}}`},
		`403 {"error":{"code":403,"message":"Request blocked: prompt injection patterns detected"}}`},
	{"deepseek", "deepseek/v1/chat/completions", "api.deepseek.com/v1/chat/completions", "deepseek-chat", []string{`402 {"error":{"message":"Insufficient Balance"}}`}, ""},
	{"together", "together/v1/chat/completions", "api.together.ai/v1/chat/completions", "meta/llama", []string{`402 {"error":{"message":"Payment Required"}}`}, ""},
	{"fireworks", "fireworks/v1/chat/completions", "api.fireworks.ai/inference/v1/chat/completions", "accounts/fireworks/models/llama",
		[]string{`402 {"error":{"message":"Account is not on a paid plan or has exceeded usage limits."}}`, `412 {"error":{"message":"Account is suspended"}}`},
		`412 {"error":{"message":"The LoRA model could not be loaded"}}`},
	{"opencode-zen", "opencode-zen/v1/chat/completions", "opencode.ai/zen/v1/chat/completions", "big-pickle", []string{`401 {"error":{"type":"CreditsError","message":"Insufficient balance"}}`}, ""},
	{"zai", "zai/v1/chat/completions", "api.z.ai/api/coding/paas/v4/chat/completions", "glm-5.2",
		[]string{`429 {"error":{"code":"1308","message":"Usage limit reached for 5 hours."}}`, `429 {"error":{"code":"1113","message":"Insufficient balance or no resource package. Please recharge."}}`}, ""},
	{"kimi", "kimi/v1/messages", "api.kimi.com/coding/v1/messages", "kimi-k3",
		[]string{`429 {"error":{"message":"You've reached your 5-hour usage limit. Your quota will reset when the current 5-hour window ends."}}`, `429 {"error":{"message":"Your organization's Extra Usage balance has run out."}}`}, ""},
	{"grok", "grok/v1/chat/completions", "api.x.ai/v1/chat/completions", "grok-4", []string{`403 {"code":"permission-denied","error":"Your team has used all available credits or reached its monthly spending limit."}`},
		`403 {"code":"permission-denied","error":"Your API key or team doesn't have permission to perform the action."}`},
	{"qwen", "qwen/v1/chat/completions", "coding-intl.dashscope.aliyuncs.com/v1/chat/completions", "qwen3-coder", []string{`429 {"error":{"code":"insufficient_quota","message":"hour allocated quota exceeded"}}`}, ""},
	{"qwen-token", "qwen-token/v1/chat/completions", "token-plan.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1/chat/completions", "qwen3-coder", []string{`429 {"error":{"code":"insufficient_quota","message":"week allocated quota exceeded"}}`}, ""},
	{"qwen-token", "qwen-anthropic/v1/messages", "token-plan.ap-southeast-1.maas.aliyuncs.com/apps/anthropic/v1/messages", "qwen3-coder", []string{`429 {"error":{"type":"rate_limit_error","message":"hour allocated quota exceeded"}}`}, ""},
	{"mine", "mine/v1/chat/completions", "gateway.example/v1/chat/completions", "any", []string{`402 {"error":{"message":"no credit"}}`}, ""},
}

// theirs is the flag for the last one, which only its owner knows.
var theirs = []string{"--openai-compatible", "mine=https://gateway.example/v1"}

func TestEachDoorOfTheTableHasALine(t *testing.T) {
	for _, p := range providerTable.Table {
		for _, d := range p.Doors {
			if !slices.ContainsFunc(vendors, func(v vendor) bool { return strings.HasPrefix(v.door, d.Path+"/") }) {
				t.Errorf("nobody plays /%s of %s: it wants a line in vendors", d.Path, p.Name)
			}
		}
	}
}

const azureAt = "made-up.openai.azure.com"

func init() {
	providers = append(providers, azureAt, "auth.kimi.com", "auth.x.ai", "cli-chat-proxy.grok.com")
	for _, v := range vendors {
		if host, _, _ := strings.Cut(v.lands, "/"); !slices.Contains(providers, host) {
			providers = append(providers, host)
		}
	}
}

// keyBook is the vendors' side.
type keyBook struct {
	next   map[string]string // what the next turn of a key is answered: status and error, "cut" or "drop"
	asked  []string          // the key and the address of each turn
	logins map[string]*signIn
}

// A signIn is somebody's login at Kimi or Grok.
type signIn struct {
	renewed, again int // how often it was renewed, and how often a refresh token came for the second time
	ends           time.Time
	lasts, takes   time.Duration // an access token, and the answer to a renewal that has been carried out
	dead           bool
	renewing       func()
}

func (l *signIn) token(kind string) string { return fmt.Sprintf("%s-%d", kind, l.renewed) }

// signs answers for the pages on which Kimi and Grok sign somebody in and renew his login. w.mu is held, and it unlocks.
func (w *World) signs(rw http.ResponseWriter, host, path string, body []byte) {
	reply := func(status int, v any) {
		w.mu.Unlock()
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(status)
		_ = json.NewEncoder(rw).Encode(v)
	}
	form, _ := url.ParseQuery(string(body))
	l := w.keys.logins[host]
	switch {
	case strings.HasPrefix(path, ".well-known/"):
		reply(200, map[string]string{"device_authorization_endpoint": "https://" + host + "/device", "token_endpoint": "https://" + host + "/token"})
	case form.Get("grant_type") == "":
		reply(200, map[string]any{"device_code": "d", "user_code": "ABCD", "verification_uri": "https://" + host + "/go", "interval": 5, "expires_in": 900})
	case form.Get("grant_type") == "refresh_token" && (l.dead || form.Get("refresh_token") != l.token("refresh")):
		if !l.dead {
			l.again++
		}
		reply(400, map[string]string{"error": "invalid_grant"})
	default:
		if form.Get("grant_type") == "refresh_token" {
			l.renewed++
			if l.renewing != nil {
				l.renewing()
			}
		}
		l.ends = time.Now().Add(l.lasts)
		says, takes := map[string]any{"access_token": l.token("access"), "refresh_token": l.token("refresh"), "expires_in": int(l.lasts.Seconds())}, l.takes
		w.mu.Unlock()
		time.Sleep(takes)
		w.mu.Lock()
		reply(200, says)
	}
}

// byKey answers for the vendors. w.mu is held, and it unlocks when it has answered.
func (w *World) byKey(rw http.ResponseWriter, r *http.Request, path string, body []byte) bool {
	host, rest, _ := strings.Cut(path, "/")
	login := w.keys.logins["auth.kimi.com"]
	switch {
	case host == "auth.kimi.com" || host == "auth.x.ai":
		w.signs(rw, host, rest, body)
		return true
	case host == "cli-chat-proxy.grok.com":
		login = w.keys.logins["auth.x.ai"]
	case host != azureAt && !slices.ContainsFunc(vendors, func(v vendor) bool { return strings.HasPrefix(v.lands, host+"/") }):
		return false
	}
	w.leaks(path, r.Header)
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if r.Method != "POST" {
		w.mu.Unlock()
		fmt.Fprint(rw, `{"data":[]}`)
		return true
	}
	if other := r.Header.Get("X-Api-Key"); other != "" && other != key {
		key += " and " + other
	}
	w.keys.asked = append(w.keys.asked, key+" "+path)
	says := w.keys.next[key]
	delete(w.keys.next, key)
	if strings.HasPrefix(key, "access-") && (login.dead || key != login.token("access") || !time.Now().Before(login.ends)) {
		says = `401 {"error":{"type":"authentication_error","message":"invalid access token"}}`
	}
	w.mu.Unlock()
	if says == "drop" {
		drop(rw)
		return true
	}
	if status, words, ok := strings.Cut(says, " "); ok {
		code := 0
		fmt.Sscan(status, &code)
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(code)
		fmt.Fprint(rw, words)
		return true
	}
	rw.Header().Set("Content-Type", "text/event-stream")
	first, last := fmt.Sprintf(`data: {"choices":[{"delta":{"content":"hello from %s"}}]}`, key), `data: [DONE]`
	if strings.HasSuffix(path, "/messages") {
		all := events(&Account{Name: key}, "m", Answer{})
		first, last = "data: "+strings.Join(all[:3], "\n\ndata: "), "data: "+strings.Join(all[3:], "\n\ndata: ")
	} else if strings.Contains(path, "/responses") {
		all := events(&Account{Name: "azure", Codex: true}, "m", Answer{})
		first, last = "data: "+strings.Join(all[:2], "\n\ndata: "), "data: "+strings.Join(all[2:], "\n\ndata: ")
	}
	fmt.Fprint(rw, first, "\n\n")
	rw.(http.Flusher).Flush()
	if says == "cut" {
		drop(rw)
		return true
	}
	fmt.Fprint(rw, last, "\n\n")
	return true
}

// key puts keys of a vendor into the machine, as sr add-key does.
func (m *Machine) key(v vendor, names ...string) {
	for _, name := range names {
		code, out := m.call("POST", "/_subrouter/account-import", map[string]any{"provider": v.name, "codex": map[string]any{"email": v.name + ":" + name, "auth": map[string]string{"auth_mode": "apikey", "OPENAI_API_KEY": name}}})
		if code >= 300 {
			m.stuck("does not take a key of %s: %d %s", v.name, code, out)
		}
	}
}

// asksByKey is one turn of a client that was pointed at the vendor's door, and what it got.
func (m *Machine) asksByKey(v vendor, session string) string {
	turn := []any{map[string]string{"role": "user", "content": session}}
	said := map[string]any{"model": v.model, "stream": true, "messages": turn}
	if strings.HasSuffix(v.door, "/responses") {
		said = map[string]any{"model": v.model, "stream": true, "input": turn}
	}
	raw, _ := json.Marshal(said)
	req := must1(http.NewRequest("POST", "http://"+door+"/"+v.door, strings.NewReader(string(raw))))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer the-clients-own")
	req.Header.Set("X-Api-Key", "the-clients-own")
	req.Header.Set("X-Subrouter-Session", session)
	c := m.client()
	defer c.CloseIdleConnections()
	r, err := c.Do(req)
	if err != nil {
		return "no answer"
	}
	defer r.Body.Close()
	got, err := io.ReadAll(r.Body)
	if _, after, ok := strings.Cut(string(got), "hello from "); ok {
		who, _, _ := strings.Cut(after, `"`)
		if whole := slices.ContainsFunc([]string{"[DONE]", "message_stop", "response.completed"}, func(last string) bool { return strings.Contains(string(got), last) }); !whole {
			who += map[bool]string{true: ", broken off", false: ", half of it as if it were whole"}[err != nil]
		}
		return who
	}
	return fmt.Sprintf("%d %.170q", r.StatusCode, got)
}

// passes plays one turn on the first of two keys that a new machine has, which is answered with says, and another one a minute
// later. It is who answered. both: the other key is answered so too.
func (s *Stage) passes(n int, v vendor, says string, both bool) string {
	m := s.lab.machine(fmt.Sprintf("m%d", n))
	m.args = append(m.args, theirs...)
	m.up()
	defer m.leaves()
	a, b := fmt.Sprintf("a%d", n), fmt.Sprintf("b%d", n)
	m.key(v, a, b)
	time.Sleep(time.Second)
	home := m.asksByKey(v, "s")
	s.mu.Lock()
	from := len(s.keys.asked)
	s.keys.next = map[string]string{home: says}
	if both {
		s.keys.next = map[string]string{a: says, b: says}
	}
	s.mu.Unlock()
	got := m.asksByKey(v, "s")
	s.mu.Lock()
	asked, wrong := s.keys.asked[from:], ""
	for _, at := range asked {
		if _, path, _ := strings.Cut(at, " "); path != v.lands {
			wrong = ". It went to " + path
		}
	}
	s.mu.Unlock()
	time.Sleep(time.Minute)
	named := func(who string) string {
		if words, _, refused := strings.Cut(who, " "); refused && who[0] <= '9' {
			return "the client gets the " + words
		}
		return strings.NewReplacer(home, "its key", a, "the other key", b, "the other key").Replace(who)
	}
	return fmt.Sprintf("%s, asked %d times, and then %s%s", named(got), len(asked), named(m.asksByKey(v, "s")), wrong)
}

const noMoney = "neither key has money or a plan left"

var keys = []Scenario{
	{"what-each-answer-does-to-a-turn-by-key", virtual, func(s *Stage) {
		// The small tests leave it to this story what a refused key does to a turn, and the plain address of each vendor.
		n := 0
		for _, c := range []struct {
			what string
			says func(vendor) []string
		}{
			{"a turn", func(vendor) []string { return []string{""} }},
			{"no money or plan is left", func(v vendor) []string { return v.spent }},
			{noMoney, func(v vendor) []string { return v.spent[:1] }},
			{"the plan lacks the model", func(v vendor) []string {
				switch v.name {
				case "kimi":
					return []string{`403 {"error":{"message":"Your current subscription does not have access to k3.1-pro. Upgrade to higher-tier Kimi Code plans."}}`}
				case "zai":
					return []string{`429 {"error":{"code":"1311","message":"Your current subscription plan does not yet include access to glm-5.2"}}`}
				}
				return nil
			}},
			{"the key is refused", func(vendor) []string {
				return []string{`401 {"error":{"type":"authentication_error","message":"invalid api key"}}`}
			}},
			{"too many turns at once", func(vendor) []string {
				return []string{`429 {"error":{"type":"rate_limit_error","message":"Rate limit reached for requests"}}`}
			}},
			{"the vendor fails", func(vendor) []string { return []string{`500 {"error":{"message":"internal"}}`} }},
			{"the connection closes", func(vendor) []string { return []string{"drop"} }},
			{"the answer breaks off", func(vendor) []string { return []string{"cut"} }},
			{"the request is at fault", func(v vendor) []string {
				if v.own != "" {
					return []string{v.own}
				}
				return []string{`400 {"error":{"type":"invalid_request_error","message":"the tool insufficient_credit is not known"}}`}
			}},
		} {
			var order []string
			who := map[string][]string{}
			for _, v := range vendors {
				at, _, _ := strings.Cut(v.door, "/")
				for _, says := range c.says(v) {
					n++
					status, _, _ := strings.Cut(says, " ")
					got := s.passes(n, v, says, c.what == noMoney)
					if who[got] == nil {
						order = append(order, got)
					}
					who[got] = append(who[got], strings.TrimSpace(at+" "+status))
				}
			}
			s.say("%s", c.what)
			for _, got := range order {
				s.say("  %s: %s", got, strings.Join(who[got], ", "))
			}
		}
	}},
	{"a-key-that-lies-on-the-box", virtual, func(s *Stage) {
		mac, box := s.lab.machine("mac"), s.lab.machine("box").box()
		mac.up()
		box.up()
		mac.knows(box)
		v := vendors[0]
		box.key(v, "the-key-on-the-box")
		time.Sleep(time.Minute)
		s.say("the laptop has no key: %s", mac.asksByKey(v, "s1"))
		mac.key(v, "the-key-on-the-laptop")
		time.Sleep(time.Minute)
		s.say("it has one now, and the chat goes on: %s", mac.asksByKey(v, "s1"))
		s.mu.Lock()
		s.keys.next = map[string]string{"the-key-on-the-laptop": v.spent[0]}
		s.mu.Unlock()
		s.say("a new chat, and its own key has no money when it is asked: %s", mac.asksByKey(v, "s2"))
	}},
	{"kimi-and-grok-stay-signed-in", virtual, func(s *Stage) {
		for i, c := range []struct {
			signs string
			lasts time.Duration
			v     vendor
		}{
			{"kimi login work", 15 * time.Minute, vendors[slices.IndexFunc(vendors, func(v vendor) bool { return v.name == "kimi" })]},
			{"add grok", time.Hour, vendors[slices.IndexFunc(vendors, func(v vendor) bool { return v.name == "grok" })]},
		} {
			host := []string{"auth.kimi.com", "auth.x.ai"}[i]
			login := &signIn{lasts: c.lasts}
			s.keys.logins = map[string]*signIn{host: login}
			m := s.lab.machine(c.v.name)
			m.up()
			turn := func(what string) {
				before := login.renewed
				s.say("%s: %s. Renewed %d times, presented again %d times", what, m.asksByKey(c.v, "s"), login.renewed-before, login.again)
			}
			s.say("%s:\n%s", c.signs, m.says(strings.Fields(c.signs)...))
			turn("a turn")
			s.say("it went to %s", s.keys.asked[len(s.keys.asked)-1])
			login.takes = 16 * time.Second
			time.Sleep(c.lasts)
			turn("the login has run out, and the vendor takes 16 seconds to answer the renewal")
			time.Sleep(time.Minute)
			turn("a minute later")
			login.takes = time.Second
			login.renewing = func() {
				m.full.Store(true)
				time.AfterFunc(4*time.Second, func() { m.full.Store(false) })
			}
			time.Sleep(c.lasts)
			turn("it has run out again, and the disk is full for four seconds once the vendor has renewed it")
			login.renewing = nil
			m.restart()
			turn("after a restart")
			login.dead = true
			time.Sleep(c.lasts)
			turn("the login has ended for good")
			m.leaves()
		}
	}},
	// Azure costs money and the pool does not. So a chat goes there when no account can take it, a box's neither, and it comes
	// back once its cache there has gone cold.
	{"azure-goes-on-when-no-codex-account-can", virtual, func(s *Stage) {
		azure := []string{"SUBROUTER_AZURE_CODEX_ENDPOINT=https://" + azureAt + "/openai/v1", "SUBROUTER_AZURE_CODEX_API_KEY=azure-key"}
		m := s.lab.machine("mac", azure...)
		m.up()
		m.hold(&Account{Name: "c1", Codex: true, Week: 40})
		v := vendor{door: "v1/responses", model: gpt}
		s.say("a turn: %s", m.asksByKey(v, "x1"))
		s.set("c1", func(a *Account) { a.Week = 100 })
		s.say("the only Codex account has nothing left: %s", m.asksByKey(v, "x1"))
		s.say("the next turn: %s", m.asksByKey(v, "x1"))
		s.say("a new chat: %s", m.asksByKey(v, "x2"))
		s.say("Azure was asked: %s", strings.Join(s.keys.asked, ", "))
		s.set("c1", func(a *Account) { a.Week = 10 })
		m.settle()
		s.say("the account has room again, and Azure has the cache of the first chat: %s", m.asksByKey(v, "x1"))
		s.say("a new chat: %s", m.asksByKey(v, "x3"))
		s.mu.Lock()
		s.keys.next = map[string]string{"azure-key": `500 {"error":{"message":"internal"}}`}
		s.mu.Unlock()
		s.say("Azure fails at a turn of the second chat: %s", m.asksByKey(v, "x2"))
		s.say("and at the next one it is asked no more: %s", m.asksByKey(v, "x2"))
		m.restart()
		s.say("after a restart the first chat is answered by %s, and the second by %s", m.asksByKey(v, "x1"), m.asksByKey(v, "x2"))
		for range 2 {
			time.Sleep(25 * time.Minute)
			s.say("25 minutes later the first chat goes on, and is answered by %s", m.asksByKey(v, "x1"))
		}
		time.Sleep(time.Hour)
		s.say("after an hour without a turn it is answered by %s", m.asksByKey(v, "x1"))
		var booked struct{ Requests int }
		_, out := m.call("GET", "/_subrouter/azure-codex-cost", nil)
		_ = json.Unmarshal(out, &booked)
		s.say("of the %d times that Azure was asked, all but the one that failed are booked: %d", len(s.keys.asked), booked.Requests)

		air, box := s.lab.machine("air", azure...), s.lab.machine("box").box()
		air.up()
		box.up()
		c2 := &Account{Name: "c2", Codex: true, Week: 40}
		box.hold(c2)
		air.knows(box)
		s.say("a laptop without a Codex account, and its box has one: %s", air.asksByKey(v, "y1"))
		s.set("c2", func(a *Account) { a.Week = 100 })
		box.settle()
		time.Sleep(time.Minute)
		s.say("the box's has nothing left either. Codex opens a socket, which Azure does not have, and by a 426 it asks again without one:")
		air.chat("y2", gpt).socketTry("")
		s.say("it is answered by %s", air.asksByKey(v, "y2"))

		// Until 2026-12-29 the first of these went to Azure, and the chat stayed there, though two accounts had room.
		pro := s.lab.machine("pro", azure...)
		pro.up()
		pro.hold(&Account{Name: "c3", Codex: true, Week: 40, WeekRolls: hours(30)}, &Account{Name: "c4", Codex: true, Week: 40, WeekRolls: hours(120)})
		s.set("c2", func(a *Account) { a.Week = 40 })
		box.settle()
		pro.knows(box)
		s.say("a laptop with two accounts, and its box has room again: %s", pro.asksByKey(v, "z1"))
		spent := func(a *Account) { a.Week, a.Next = 100, []Answer{{Inside: "usage_limit_reached"}} }
		s.set("c3", spent)
		s.say("its account says inside a 200 that it has nothing left: %s", pro.asksByKey(v, "z1"))
		s.set("c2", spent)
		s.set("c4", spent)
		s.say("the two others say so too: %s", pro.asksByKey(v, "z1"))
	}},
}

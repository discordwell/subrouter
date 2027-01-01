//go:build edge

package edge

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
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

// The words are from the vendors' pages on errors, read on 2026-12-29, but for those of Grok and OpenCode Zen, which are
// from memory, and those of Gemini, which people quote in Google's forum: its page has the status alone.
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
	{"gemini", "gemini/v1/chat/completions", "generativelanguage.googleapis.com/v1beta/openai/chat/completions", "gemini-helium",
		[]string{`402 [{"error":{"code":402,"message":"Your prepayment credits are depleted."}}]`, `429 [{"error":{"code":429,"message":"You exceeded your current quota, please check your plan and billing details. Please retry in 7h12m5.2s.","status":"RESOURCE_EXHAUSTED"}}]`}, ""},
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
	// costs is how many turns each key has answered that costs money by use: one of Azure, Anthropic or OpenAI. may is those that may,
	// since somebody has said so on their machine, or asked for that very key.
	costs map[string]int
	may   map[string]bool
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
	byUse := host == "api.openai.com" && w.who(r) == nil || host == "api.anthropic.com" && r.Header.Get("X-Api-Key") != ""
	switch {
	case host == "auth.kimi.com" || host == "auth.x.ai":
		w.signs(rw, host, rest, body)
		return true
	case host == "cli-chat-proxy.grok.com":
		login = w.keys.logins["auth.x.ai"]
	case host != azureAt && !byUse && !slices.ContainsFunc(vendors, func(v vendor) bool { return strings.HasPrefix(v.lands, host+"/") }):
		return false
	}
	w.leaks(path, r.Header)
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if key == "" {
		key = cmp.Or(r.Header.Get("X-Api-Key"), r.Header.Get("X-Goog-Api-Key"))
	}
	if r.Method != "POST" {
		w.mu.Unlock()
		fmt.Fprint(rw, `{"data":[]}`)
		return true
	}
	if other := r.Header.Get("X-Api-Key"); other != "" && other != key && !byUse {
		key += " and " + other
	}
	w.keys.asked = append(w.keys.asked, key+" "+path)
	says := w.keys.next[key]
	delete(w.keys.next, key)
	if strings.HasPrefix(key, "access-") && (login.dead || key != login.token("access") || !time.Now().Before(login.ends)) {
		says = `401 {"error":{"type":"authentication_error","message":"invalid access token"}}`
	}
	if host == azureAt || byUse {
		w.costsMoney(key, turnID.FindString(string(body)), says)
	}
	if strings.Contains(path, "/models/") {
		w.byGemini(rw, r, path, says, body)
		return true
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
		name := "azure"
		if byUse {
			name = key
		}
		all := events(&Account{Name: name, Codex: true}, "m", Answer{})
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

// costsMoney books a turn that costs money, and holds that somebody has said that it may. Whether a plan or a credit could have
// served it is judged once its answer is there. w.mu is held.
func (w *World) costsMoney(key, id, says string) {
	if !w.keys.may[key] {
		w.judge.broke(paidLast, "%s costs money with %s, and nobody has said that it may", cmp.Or(id, "a turn"), key)
	}
	if says != "" && says != "cut" {
		return
	}
	if w.keys.costs == nil {
		w.keys.costs = map[string]int{}
	}
	w.keys.costs[key]++
	w.tape.line("  a turn costs money with %s", key)
	if id != "" {
		w.calls = append(w.calls, Call{At: time.Now(), Turn: id, Account: key, Kind: "begun"})
	}
}

// pays says for this machine whether turns may cost money, as sr config set does, and names the keys that lie there.
func (m *Machine) pays(said string, keys ...string) {
	m.writes(func(set map[string]any) { set["pay_when_plans_are_spent"] = said })
	time.Sleep(5 * time.Second) // until the daemon goes by it
	m.lab.mayPay(said != "off", keys...)
}

// mayPay tells the judge whether these keys may cost money from now on.
func (l *Lab) mayPay(may bool, keys ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.keys.may == nil {
		l.keys.may = map[string]bool{}
	}
	for _, key := range keys {
		if l.keys.may[key] = may; l.account(key) != nil {
			l.account(key).mayPay = may
		}
	}
}

// logged is all that its daemons have logged.
func (m *Machine) logged() string { return string(must1(os.ReadFile(filepath.Join(m.home, "log")))) }

// azure is the environment of a machine that has a key for Azure.
func azure(key string) []string {
	return []string{"SUBROUTER_AZURE_CODEX_ENDPOINT=https://" + azureAt + "/openai/v1", "SUBROUTER_AZURE_CODEX_API_KEY=" + key}
}

// paidTooSoon is why a turn should not have been paid in the way that it was, for money or out of an account's credits: one of
// these accounts could serve it on its plan, or at least on credits. w.mu is held.
func (w *World) paidTooSoon(model string, call Call, able []string, at time.Time) string {
	got := w.account(call.Account)
	if got != nil && !call.Credits {
		return ""
	}
	known := func(a *Account, spent bool) bool {
		since := a.toldSince(at, spent)
		return !since.IsZero() && at.Sub(since) > looksAgain
	}
	if got != nil && !known(got, true) {
		return "" // nobody has read yet that its plan is spent
	}
	for _, name := range able {
		a := w.account(name)
		onPlan := !a.pastPlan(model, at)
		switch {
		case a == got, got != nil && (!onPlan || a.Meters == byUse), onPlan && !known(a, false): // a seat that is billed by use has no plan
		case slices.ContainsFunc(w.calls, func(s Call) bool { return s.Account == name && s.Kind != "begun" && at.Sub(s.At) < 10*time.Minute }):
			// It has just refused somebody, for whatever reason.
		case got == nil:
			return fmt.Sprintf("it costs money with %s, though %s could serve it (%.1f%% of its week and %.1f%% of its five hours are used, and it has %.1f credits)", call.Account, name, a.Week, a.Five, a.Credits)
		default:
			return fmt.Sprintf("it takes credits of %s, though %s has some of its plan left (%.1f%% of its week and %.1f%% of its five hours are used)", got.Name, name, a.Week, a.Five)
		}
	}
	return ""
}

// looksAgain is after how long a chat that is past the plans has surely looked for one again, and the daemon has read the accounts.
const looksAgain = 8 * time.Minute

// toldSince is since when the daemon has been told each time that a limit of the plan is spent, or that none is nearly so. It is zero
// where it was told something else last, or nothing lately.
func (a *Account) toldSince(at time.Time, spent bool) (since time.Time) {
	for i := len(a.heard) - 1; i >= 0; i-- {
		t := a.heard[i]
		if t.at.After(at) {
			continue
		}
		if since.IsZero() && at.Sub(t.at) > 10*time.Minute || spent && t.week < 100 && t.five < 100 || !spent && (t.week > 90 || t.five > 75) {
			break
		}
		since = t.at
	}
	return since
}

// pastThePlans is for a world in which plans run out. In two of three the machine, which has yet to start, has a key for Azure, and in
// half of those nobody has said that it may cost money. What it gives back lets some accounts of OpenAI have credits, and in half the
// worlds all of them have nearly used up their week. It draws numbers of its own, so that no other one of a world depends on them.
func (l *Lab) pastThePlans(m *Machine) (credits func(...*Account)) {
	draw := rand.New(rand.NewPCG(uint64(*seed), 13))
	if key := "azure-key-of-" + m.name; draw.IntN(3) > 0 {
		for _, one := range azure(key) {
			name, value, _ := strings.Cut(one, "=")
			m.env[name] = value
		}
		if draw.IntN(2) == 0 {
			m.writes(func(set map[string]any) { set["pay_when_plans_are_spent"] = "on" })
			l.keys.may = map[string]bool{key: true}
		}
	}
	dry := draw.IntN(2) == 0
	// In every third world the extra usage of a Claude account may be spent, and half of them have some. That is drawn apart as well.
	apart := rand.New(rand.NewPCG(uint64(*seed), 14))
	extra := apart.IntN(3) == 0
	if extra {
		for _, each := range l.machines { // one process plays them all, so they go by the same rules
			each.writes(func(set map[string]any) { set["pay_when_plans_are_spent"] = "extra_usage" })
		}
		l.keys.may = map[string]bool{"azure-key-of-" + m.name: true}
	}
	return func(all ...*Account) {
		for _, a := range all {
			if extra && !a.Codex && apart.IntN(2) == 0 {
				a.Credits, a.mayPay = 1+10*apart.Float64(), true
			}
			what := draw.IntN(6)
			if dry && a.Codex {
				a.Week, what = 90+10*draw.Float64(), 2*what
			}
			switch {
			case !a.Codex || a.Meters == byUse:
			case what == 0:
				a.Unlimited = true
			case what < 4:
				a.Credits = 1 + 30*draw.Float64()
			}
		}
	}
}

// key puts keys of a vendor into the machine, as sr add-key does.
func (m *Machine) key(v vendor, names ...string) {
	for _, name := range names {
		label := v.name + ":" + name
		if v.name == "codex" {
			label = "apikey:" + name
		}
		code, out := m.call("POST", "/_subrouter/account-import", map[string]any{"provider": v.name, "codex": map[string]any{"email": label, "auth": map[string]string{"auth_mode": "apikey", "OPENAI_API_KEY": name}}})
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
	// Azure costs money and the pool does not. So a chat goes there when no account can take it, a box's neither, and it is back on
	// a plan as soon as one has room.
	{"azure-goes-on-when-no-codex-account-can", virtual, func(s *Stage) {
		m := s.lab.machine("mac", azure("azure-key")...)
		m.up()
		m.pays("on", "azure-key")
		m.hold(&Account{Name: "c1", Codex: true, Week: 40})
		v := vendor{door: "v1/responses", model: gpt}
		s.say("a turn: %s", m.asksByKey(v, "x1"))
		s.set("c1", func(a *Account) { a.Week = 100 })
		s.say("the only Codex account has nothing left: %s", m.asksByKey(v, "x1"))
		s.say("the next turn: %s", m.asksByKey(v, "x1"))
		s.say("a new chat: %s", m.asksByKey(v, "x2"))
		s.say("Azure was asked: %s", strings.Join(s.keys.asked, ", "))
		s.mu.Lock()
		s.keys.next = map[string]string{"azure-key": `500 {"error":{"message":"internal"}}`}
		s.mu.Unlock()
		s.say("Azure fails at a turn of the second chat: %s", m.asksByKey(v, "x2"))
		s.say("and at the next one it is asked again, since nobody else is there: %s", m.asksByKey(v, "x2"))
		m.restart()
		s.say("after a restart the first chat is answered by %s, and the second by %s", m.asksByKey(v, "x1"), m.asksByKey(v, "x2"))
		s.set("c1", func(a *Account) { a.Week = 10 })
		time.Sleep(time.Second) // or the page is as old as the refusal after the restart, and says nothing against that
		m.settle()
		s.say("the account has room again: the first chat is answered by %s, the second by %s, and a new one by %s", m.asksByKey(v, "x1"), m.asksByKey(v, "x2"), m.asksByKey(v, "x3"))
		s.lab.lose(m, "chatgpt.com", false)
		s.lab.closed(Trouble{From: m.id, To: "chatgpt.com", Err: syscall.ECONNREFUSED}, 2*time.Minute)
		s.say("nobody gets through to OpenAI for two minutes, which says nothing of its plans, and the turn waits: %s", m.asksByKey(v, "x3"))
		s.say("Codex begins the first chat anew, on a socket, which cannot read what Azure has sealed:")
		m.chat("x1", gpt).socketTry("")
		time.Sleep(time.Hour)
		s.say("and an hour later, when nothing of it is at Azure any more:")
		m.chat("x1", gpt).socketTry("")
		var booked struct{ Requests int }
		_, out := m.call("GET", "/_subrouter/azure-codex-cost", nil)
		_ = json.Unmarshal(out, &booked)
		s.say("of the %d times that Azure was asked, all but the one that failed are booked: %d", len(s.keys.asked), booked.Requests)

		air, box := s.lab.machine("air", azure("azure-key")...), s.lab.machine("box").box()
		air.up()
		air.pays("on", "azure-key")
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
		s.set("c2", func(a *Account) { a.Week = 40 })
		box.settle()
		s.say("the box's has room again, and the chat is answered by %s", air.asksByKey(v, "y2"))

		// Until 2026-12-29 the first of these went to Azure, and the chat stayed there, though two accounts had room.
		pro := s.lab.machine("pro", azure("azure-key")...)
		pro.up()
		pro.pays("on", "azure-key")
		pro.hold(&Account{Name: "c3", Codex: true, Week: 40, WeekRolls: hours(30)}, &Account{Name: "c4", Codex: true, Week: 40, WeekRolls: hours(120)})
		pro.knows(box)
		s.say("a laptop with two accounts, and its box has one: %s", pro.asksByKey(v, "z1"))
		spent := func(a *Account) { a.Week, a.Next = 100, []Answer{{Inside: "usage_limit_reached"}} }
		s.set("c3", spent)
		s.say("its account says inside a 200 that it has nothing left: %s", pro.asksByKey(v, "z1"))
		s.set("c2", spent)
		s.set("c4", spent)
		s.say("the two others say so too: %s", pro.asksByKey(v, "z1"))
	}},
	// Nobody pays without having said so, also where a key has been set up for long, and is told what lies there.
	// Whoever comes with keys alone has nothing else to serve with, and needs no word (2026-12-29).
	{"a-key-alone-serves", virtual, func(s *Stage) {
		m := s.lab.machine("mac", azure("azure-key")...)
		m.up()
		m.key(vendor{name: "claude"}, "sk-ant-own")
		m.key(vendor{name: "codex"}, "sk-own")
		m.restart()
		openai, anthropic := vendor{door: "v1/responses", model: gpt}, vendor{door: "v1/messages", model: opus}
		turns := func(when string) {
			s.say("%s: sr status names keys that are not used: %v", when, strings.Contains(m.says("status"), "Set up here and not used"))
			s.say("  a turn of Codex: %s", m.asksByKey(openai, "x1"))
			s.say("  one of Claude Code: %s", m.asksByKey(anthropic, "y1"))
		}
		s.lab.mayPay(true, "azure-key", "sk-ant-own", "sk-own")
		turns("keys and no plan")
		s.lab.mayPay(false, "sk-ant-own")
		m.hold(&Account{Name: "a1", Week: 100})
		m.settle()
		turns("a plan of Claude beside them, and it is spent")
		s.set("a1", func(a *Account) { a.Week = 10 })
		m.settle()
		turns("it has room again")
		m.pays("off", "azure-key", "sk-ant-own", "sk-own")
		turns("he said off")
	}},

	{"nothing-costs-money-until-somebody-says-so", virtual, func(s *Stage) {
		m := s.lab.machine("mac", append(azure("azure-key"), "SUBROUTER_CLAUDE_FABLE_API_KEY=fable-key")...)
		m.up()
		m.hold(&Account{Name: "a1", Week: 100}, &Account{Name: "c1", Codex: true, Week: 100})
		m.settle()
		m.key(vendor{name: "claude"}, "sk-ant-own")
		m.key(vendor{name: "codex"}, "sk-own")
		m.key(vendors[0], "sk-or-own")
		m.restart()
		notes := func(says ...string) string {
			_, after, _ := strings.Cut(m.says(says...), "Set up here")
			line, _, _ := strings.Cut(after, "\n")
			return "Set up here" + line
		}
		s.say("sr status: %s", notes("status"))
		s.say("the log: %d line", strings.Count(m.logged(), "set up here and not used"))
		openai, anthropic := vendor{door: "v1/responses", model: gpt}, vendor{door: "v1/messages", model: opus}
		turns := func() {
			s.say("  a turn of Codex: %s", m.asksByKey(openai, "x1"))
			s.say("  one of Claude Code: %s", m.asksByKey(anthropic, "y1"))
			fables := anthropic
			fables.model = fable
			s.say("  one of Fable: %s", m.asksByKey(fables, "y2"))
			s.say("  one of OpenRouter, for which a key is the only way: %s", m.asksByKey(vendors[0], "z1"))
		}
		turns()
		helper := m.chat("y3", opus, "X-Claude-Code-Agent-Id", "helper")
		s.mu.Lock()
		s.keys.may = map[string]bool{"sk-own": true}
		s.mu.Unlock()
		c := m.chat("x2", gpt)
		c.pin = "sk-own"
		c.turn()
		s.say("he said: sr config set pay_when_plans_are_spent on")
		m.says("config", "set", "pay_when_plans_are_spent", "on")
		m.pays("on", "azure-key", "fable-key", "sk-ant-own", "sk-own")
		turns()
		helper.turn()
		s.say("both plans have room again")
		for _, name := range []string{"a1", "c1"} {
			s.set(name, func(a *Account) { a.Week = 10 })
		}
		m.settle()
		turns()
		helper.turn()
		m.pays("off", "azure-key", "fable-key", "sk-ant-own", "sk-own")
		s.say("off, and sr status says nothing of it: %v", !strings.Contains(m.says("status"), "Set up here"))
	}},
	// Until 2026-12-29 the key was paid before the box was asked, whose plan had Fable.
	{"fable-costs-money-only-when-no-box-has-any", virtual, func(s *Stage) {
		mac, box := s.lab.machine("mac", "SUBROUTER_CLAUDE_FABLE_API_KEY=fable-key"), s.lab.machine("box").box()
		mac.up()
		box.up()
		mac.pays("on", "fable-key")
		mac.hold(&Account{Name: "m1", Week: 20, Fable: 100})
		box.hold(&Account{Name: "b1", Week: 20, Fable: 50, WeekRolls: hours(1)})
		mac.knows(box)
		c := mac.chat("x", fable)
		s.say("nobody has Fable here, and the box has some:")
		c.turn()
		s.set("b1", func(a *Account) { a.Fable = 100 })
		s.say("the box has none either:")
		c.turn()
		c.turn()
		time.Sleep(100 * time.Minute)
		s.say("the week of the box's account has rolled:")
		c.turn()
	}},
	// Anthropic bills what a Claude account does past its plan as extra usage, where its owner has that. It costs money, so it serves only once
	// somebody has said so by its name, and then after every plan and after a saved reset that may be used.
	{"claude-goes-on-with-its-extra-usage", virtual, func(s *Stage) {
		mac, box := s.lab.machine("mac"), s.lab.machine("box").box()
		mac.up()
		box.up()
		mac.hold(&Account{Name: "a1", Week: 60, WeekRolls: hours(100), Credits: 6})
		box.hold(&Account{Name: "b1", Week: 60, WeekRolls: hours(150)})
		mac.knows(box)
		s.mu.Lock()
		s.burn = 1
		s.mu.Unlock()
		x, y := mac.chat("x", opus), mac.chat("y", fable)
		x.turn()
		s.set("a1", func(a *Account) { a.Week = 100 })
		s.set("b1", func(a *Account) { a.Week = 100 })
		mac.settle()
		box.settle()
		s.say("nobody has a plan left, and a1 has extra usage:")
		s.say("  he hears: %s", x.turn().Body)
		mac.pays("on")
		s.say("he said on, which is for keys: %d", x.turn().Code)
		mac.pays("extra_usage", "a1")
		s.say("he said extra_usage:")
		x.turn()
		y.turn()
		for _, line := range strings.Split(mac.says("status"), "\n") {
			if strings.Contains(line, "on extra usage") {
				s.say("sr status: %s ... on extra usage", strings.Fields(line)[0])
			}
		}
		s.set("b1", func(a *Account) { a.Week = 10 })
		box.settle()
		s.say("the box has a plan again:")
		x.turn()
		s.set("b1", func(a *Account) { a.Week = 100 })
		box.settle()
		mac.writes(func(set map[string]any) { set["claim_resets"] = true })
		s.set("a1", func(a *Account) { a.Resets = []*Reset{{ID: "saved", Ends: hours(300)}} })
		mac.settle()
		s.say("it has none any more, and a1 has a saved reset, which may be used:")
		x.turn()
		s.set("a1", func(a *Account) { a.Week = 100 })
		mac.settle()
		s.say("that week is gone too, and the last of the extra usage goes:")
		for range 6 {
			x.turn()
		}
		s.set("a1", func(a *Account) { a.Credits = 50 })
		time.Sleep(3 * time.Minute)
		mac.says("status")
		time.Sleep(5 * time.Second)
		s.say("he has bought more, and looks at sr status:")
		x.turn()
	}},
	// The credits of a Codex account come after every week of a plan and before anything that costs money.
	{"codex-goes-on-with-its-credits", virtual, func(s *Stage) {
		mac, box := s.lab.machine("mac", azure("azure-key")...), s.lab.machine("box").box()
		mac.up()
		box.up()
		mac.pays("on", "azure-key")
		mac.hold(&Account{Name: "c1", Codex: true, Week: 60, WeekRolls: hours(20), Credits: 30}, &Account{Name: "c2", Codex: true, Week: 60, WeekRolls: hours(100), Unlimited: true})
		box.hold(&Account{Name: "b1", Codex: true, Week: 60, WeekRolls: hours(150)})
		mac.knows(box)
		s.mu.Lock()
		s.burn = 1
		s.mu.Unlock()
		x, y := mac.chat("x", gpt), mac.chat("y", gpt)
		x.turn()
		for _, name := range []string{"c1", "c2"} {
			s.set(name, func(a *Account) { a.Week = 100 })
		}
		mac.settle()
		s.say("both accounts here are past their plans and have credits, and the box has a plan:")
		x.turn()
		y.turn()
		s.set("b1", func(a *Account) { a.Week = 100 })
		box.settle()
		s.say("so is the box's, which has none:")
		x.turn()
		y.turn()
		for _, line := range strings.Split(mac.says("status"), "\n") {
			if strings.Contains(line, "on credits") {
				s.say("sr status: %s ... on credits", strings.Fields(line)[0])
			}
		}
		by := map[string]int{}
		s.quietly(func() {
			answers := make([]Answered, 6)
			var all sync.WaitGroup
			for i := range answers {
				all.Go(func() { answers[i] = mac.chat(fmt.Sprintf("z%d", i), gpt).turn() })
			}
			all.Wait()
			for _, a := range answers {
				by[a.By]++
			}
			s.set("c1", func(a *Account) { a.Credits = 3 })
		})
		s.say("six chats at once spread over them: %v", by)
		s.say("each goes on where its cache is, until the credits of c1 are used up:")
		for range 3 {
			x.turn()
			y.turn()
		}
		s.set("b1", func(a *Account) { a.Week = 10 })
		box.settle()
		time.Sleep(6 * time.Minute)
		s.say("the box has a plan again:")
		x.turn()
		y.turn()
		s.set("b1", func(a *Account) { a.Week = 100 })
		s.set("c2", func(a *Account) { a.Unlimited = false })
		box.settle()
		mac.settle()
		s.say("nobody has a plan or a credit:")
		x.turn()
		for _, m := range []*Machine{mac, box} {
			for _, line := range strings.Split(m.logged(), "\n") {
				if _, said, ok := strings.Cut(line, "the first answer of this kind from an account that goes on with its credits"); ok {
					s.say("the log of %s: the first answer on credits:%s", m.name, said)
				}
			}
		}
	}},
	// The same on Codex's socket, which stays open between the turns.
	{"codex-goes-on-with-its-credits-on-its-socket", virtual, func(s *Stage) {
		mac, box := s.lab.machine("mac"), s.lab.machine("box").box()
		mac.up()
		box.up()
		mac.hold(&Account{Name: "c1", Codex: true, Week: 60, WeekRolls: hours(20), Credits: 50})
		box.hold(&Account{Name: "b1", Codex: true, Week: 100, WeekRolls: hours(150), Credits: 50})
		mac.knows(box)
		c := mac.chat("x", gpt)
		c.SocketTurn()
		s.set("c1", func(a *Account) { a.Week = 100 })
		mac.settle()
		s.say("c1 is past its plan, and nobody else has one:")
		c.SocketTurn()
		s.set("b1", func(a *Account) { a.Week = 10 })
		box.settle()
		time.Sleep(6 * time.Minute)
		s.say("the box has a plan again:")
		c.SocketTurn()
		s.set("b1", func(a *Account) { a.Week = 100 })
		box.settle()
		time.Sleep(6 * time.Minute)
		s.say("it is spent as well, and the chat goes on there, where its cache is, with the credits:")
		c.SocketTurn()
		s.set("c1", func(a *Account) { a.Week = 10 })
		mac.settle()
		time.Sleep(6 * time.Minute)
		s.say("c1 has a plan again:")
		c.SocketTurn()
	}},
}

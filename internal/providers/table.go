package providers

import (
	"bytes"
	"net/http"
	"strings"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/gemini"
)

// Table is every provider that is not Claude or Codex, in the order in which messages name them.
// docs/provider-adapters.md says how to add one: a row here, and a line in internal/edge/keys_test.go.
var Table = []Provider{
	{Name: account.ProviderKimi, Also: []string{"kimi-for-coding"}, Models: "kimi-", Pays: "subscription, per request", Prepare: bothKeys, Read: kimiRead,
		Doors: []Door{{Path: "kimi", Key: "https://api.kimi.com/coding/v1", Speaks: Messages}}},
	{Name: account.ProviderZAI, Also: []string{"glm"}, Models: "glm-", Pays: "subscription, per request", Read: zaiRead, Doors: door("zai", "https://api.z.ai/api/coding/paas/v4")},
	{Name: account.ProviderOpenRouter, Also: []string{"open-router"}, Slash: true, Pays: "credits, per token", KeyPage: "/key", Doors: door("openrouter", "https://openrouter.ai/api/v1")},
	{Name: account.ProviderDeepSeek, Models: "deepseek-", Pays: "credits, per token", Doors: door("deepseek", "https://api.deepseek.com")},
	{Name: account.ProviderTogether, Also: []string{"together-ai"}, Slash: true, Pays: "credits, per token", Doors: door("together", "https://api.together.ai/v1")},
	{Name: account.ProviderFireworks, Also: []string{"fireworks-ai"}, Slash: true, Pays: "credits, per token", Doors: door("fireworks", "https://api.fireworks.ai/inference/v1")},
	{Name: account.ProviderOpenCodeZen, Also: []string{"zen"}, Pays: "credits, per request", Doors: door("opencode-zen", "https://opencode.ai/zen/v1")},
	{Name: account.ProviderGrok, Also: []string{"xai", "x-ai"}, Models: "grok-", Pays: "api key, per token", Prepare: grokPrepare,
		Doors: []Door{{Path: "grok", Key: "https://api.x.ai/v1", Login: "https://cli-chat-proxy.grok.com/v1"}}}, // a login is served by the proxy of Grok's own program
	{Name: "gemini", Models: "gemini-", Pays: "api key, per token", KeyPage: NotAsked, Read: geminiRead, Wire: gemini.Messages, Doors: door("gemini", "https://generativelanguage.googleapis.com/v1beta/openai")},
	{Name: account.ProviderQwen, Also: []string{"dashscope", "modelstudio"}, Models: "qwen", Pays: "coding plan, per invocation", Doors: door("qwen", "https://coding-intl.dashscope.aliyuncs.com/v1")},
	// One plan with two doors.
	{Name: account.ProviderQwenToken, Also: []string{"tokenplan", "qwen-tokenplan"}, Pays: "token plan", Prepare: withVersion, Doors: []Door{
		{Path: "qwen-token", Key: "https://token-plan.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1"},
		{Path: "qwen-anthropic", Also: []string{"qwen-token-anthropic", "tokenplan-anthropic"}, Key: "https://token-plan.ap-southeast-1.maas.aliyuncs.com/apps/anthropic", Speaks: Messages}}},
}

func door(path, address string) []Door { return []Door{{Path: path, Key: address}} }

func withVersion(h http.Header, _ account.Account, _ string) {
	if h.Get("Anthropic-Version") == "" {
		h.Set("Anthropic-Version", "2023-06-01")
	}
}

func bothKeys(h http.Header, a account.Account, model string) {
	h.Set("X-Api-Key", a.Token)
	withVersion(h, a, model)
}

// grokPrepare: the proxy of Grok's own program takes a login only from a request that says it comes
// from there. A client's own words to that effect go, or they would reach the page for keys.
func grokPrepare(h http.Header, a account.Account, model string) {
	h.Del("X-XAI-Token-Auth")
	h.Del("X-Grok-Model-Override")
	if a.AuthMode != account.AuthModeOAuth {
		return
	}
	h.Set("X-XAI-Token-Auth", "xai-grok-cli")
	if model = strings.TrimSpace(model); model != "" {
		h.Set("X-Grok-Model-Override", model)
	}
}

// kimiRead goes by the words: at Kimi a 429 is a spent plan, too many turns at once or no room, and a 403 a plan
// without the model or a membership that Kimi could not look up (kimi.com/code/docs/en/kimi-code/error-reference.html).
func kimiRead(a Answer) Reading {
	r, _, words := common(a)
	switch {
	case has(words, "your current subscription does not have access to", "your current plan supports only"):
		r.Says = WrongModel
	case has(words, "unable to verify your membership"):
		r.Says = Yours
	case has(words, "concurrent request limit"):
		r.Says = Burst
	case has(words, "engine is currently overloaded"):
		r.Says = Overloaded
	case has(words, "extra usage"): // that of an organization is used up; the other sentences name it as what to buy
		r.Says = Spent
	}
	return r
}

// geminiRead: Google calls a key that it refuses a bad request, and speaks of a quota for a minute's limit as for a day's,
// with the time to wait in the sentence alone (discuss.ai.google.dev/t/82899, ai.google.dev/gemini-api/docs/troubleshooting).
func geminiRead(a Answer) Reading {
	r, _, words := common(a)
	if has(words, "api key not valid", "api key expired", "reported as leaked", "project has been denied access") {
		r.Says = LoginEnded
	}
	if a.Status == http.StatusForbidden && bytes.Contains(a.Body, []byte("FREE_TIER_VERIFICATION_REQUIRED")) { // until its owner has shown a phone or paid
		r.Says = LoginEnded
	}
	if _, in, ok := strings.Cut(words, "please retry in "); ok && a.Status == http.StatusTooManyRequests {
		in, _, _ = strings.Cut(in, "s")
		if wait, err := time.ParseDuration(in + "s"); err == nil {
			r.Until = a.Now.Add(wait)
			if wait < time.Minute {
				r.Says = Burst
			}
		}
	}
	return r
}

// zaiRead: Z.AI answers 429 to all of it and says by a number what it means (docs.z.ai/api-reference/api-code).
func zaiRead(a Answer) Reading {
	r, code, _ := common(a)
	switch code {
	case "1113", "1308", "1309", "1310", "1314": // no balance, a limit reached, the plan ended, the week or month spent, a company's plan ended
		r.Says = Spent
	case "1315": // a key for another kind of plan
		r.Says = LoginEnded
	case "1305":
		r.Says = Overloaded
	case "1311":
		r.Says = WrongModel
	}
	return r
}

// Package models is the one place that names models. A new one is a row of table, and the rest of the program asks for it by its
// family or by what it is for (models.go). TestNothingElseNamesAModel holds that.
package models

import (
	"slices"
	"strings"
)

// Price is a model's API list price, in US dollars per million tokens.
type Price struct {
	New, Read, ShortWrite, LongWrite, Output float64
}

// Model is one version of a model.
type Model struct {
	ID string // by its provider's own API
	// From is the day on which its price began to hold, "" for before the first record of any daemon. A model whose price
	// changed has a row for each.
	From string
	Price
	Bedrock string // its name there, where that is not "anthropic." and the ID
	// Quota is the code of its tokens per minute there, over the regions of one continent, for a daemon that asks AWS for more.
	Quota string
}

// table is every model that has a price, or that the program asks for by itself. The first row of a family is the one in use:
// what "opus" means, what stands in for a model that has run out, what the daemon asks. A model that is out and not to be used
// yet stands below it. A name without a row works by its family and has no price.
//
// Read on 2026-12-28 from platform.claude.com/docs/en/about-claude/pricing and developers.openai.com/api/docs/pricing, the days
// from the release notes and the changelog there, the names at Bedrock from claude-on-amazon-bedrock-legacy, and the quotas on
// 2026-12-29 from docs.aws.amazon.com/general/latest/gr/bedrock.html. What OpenAI does not list any more has the price from
// before. A short cache write is Claude's of 5 minutes and OpenAI's of 30, a long one Claude's of an hour. OpenAI's of 12 hours is
// not told apart, so both columns of its models have the short price.
//
// Google's are from ai.google.dev/gemini-api/docs/pricing, read on 2027-01-01. What it writes into its cache costs what any new token
// does, and a quarter more from 2027-01-12 on.
//
// Not applied, since the records are sums and no single prompts: the higher price of Claude Haiku 5.5 above 100,000 tokens of
// prompt, of OpenAI's models above 272,000 and of Gemini 3.1 Pro above 200,000. Bedrock and Azure are counted at the list price too, and bill their own.
var table = []Model{
	{ID: "claude-fable-5-2", From: "2026-11-09", Price: Price{8, 0.20, 10, 16, 40}, Quota: "L-7358FD01"},
	{ID: "claude-fable-5-1", From: "2026-09-01", Price: Price{10, 0.25, 12.5, 20, 50}, Quota: "L-E8940935"},
	{ID: "claude-fable-5", Price: Price{10, 1.00, 12.5, 20, 50}, Quota: "L-9B258944"},
	{ID: "claude-opus-5-6", From: "2026-12-21", Price: Price{4, 0.20, 5, 8, 20}, Quota: "L-F3DA8C84"},
	{ID: "claude-opus-5-5", From: "2026-09-22", Price: Price{4, 0.20, 5, 8, 20}, Quota: "L-A4430697"},
	{ID: "claude-opus-5", Price: Price{5, 0.50, 6.25, 10, 25}, Quota: "L-99296DCD"},
	{ID: "claude-opus-4-8", Price: Price{5, 0.50, 6.25, 10, 25}, Quota: "L-DB99DCDB"},
	{ID: "claude-opus-4-7", Price: Price{5, 0.50, 6.25, 10, 25}, Quota: "L-5DB28B7B"},
	{ID: "claude-opus-4-6", Price: Price{5, 0.50, 6.25, 10, 25}, Bedrock: "anthropic.claude-opus-4-6-v1", Quota: "L-0AD9BBE8"},
	{ID: "claude-sonnet-5-6", From: "2026-12-21", Price: Price{2, 0.10, 2.5, 4, 10}},
	{ID: "claude-sonnet-5-5", From: "2026-10-07", Price: Price{2, 0.10, 2.5, 4, 10}},
	{ID: "claude-sonnet-5-5", From: "2026-09-28", Price: Price{2, 0.20, 2.5, 4, 10}},
	{ID: "claude-sonnet-5", Price: Price{2, 0.20, 2.5, 4, 10}},
	{ID: "claude-sonnet-4-6", Price: Price{3, 0.30, 3.75, 6, 15}},
	{ID: "claude-haiku-5-5", From: "2026-10-07", Price: Price{0.10, 0.01, 0.125, 0.20, 0.50}},
	{ID: "claude-haiku-4-5", Price: Price{1, 0.10, 1.25, 2, 5}, Bedrock: "anthropic.claude-haiku-4-5-20251001-v1:0"},
	{ID: "claude-mythos-5-2", From: "2026-11-09", Price: Price{8, 0.20, 10, 16, 40}},
	{ID: "claude-mythos-5-1", From: "2026-09-01", Price: Price{10, 0.25, 12.5, 20, 50}},
	{ID: "claude-mythos-5", Price: Price{10, 1.00, 12.5, 20, 50}},

	{ID: "gpt-6.3-astra", From: "2026-12-11", Price: Price{8, 0.40, 10, 10, 40}},
	{ID: "gpt-6.2-astra", From: "2026-11-17", Price: Price{8, 0.40, 10, 10, 40}},
	{ID: "gpt-6-astra", From: "2026-09-03", Price: Price{10, 1.00, 12.5, 12.5, 50}},
	{ID: "gpt-6.2-sol", From: "2026-11-17", Price: Price{2, 0.10, 2.5, 2.5, 10}},
	{ID: "gpt-6.1-sol", From: "2026-09-29", Price: Price{2, 0.10, 2.5, 2.5, 10}},
	{ID: "gpt-6-sol", From: "2026-09-22", Price: Price{2, 0.20, 2.5, 2.5, 10}},
	{ID: "gpt-5.6-sol", Price: Price{5, 0.50, 6.25, 6.25, 30}},
	{ID: "gpt-6.1-terra", From: "2026-10-26", Price: Price{1, 0.05, 1.25, 1.25, 5}},
	{ID: "gpt-5.6-terra", Price: Price{2, 0.20, 2.5, 2.5, 12}},
	{ID: "gpt-6-luna", From: "2026-09-22", Price: Price{0.10, 0.01, 0.125, 0.125, 0.50}},
	{ID: "gpt-5.6-luna", Price: Price{0.20, 0.02, 0.25, 0.25, 1.20}},
	{ID: "gpt-5.5", Price: Price{5, 0.50, 5, 5, 30}},
	{ID: "gpt-5.4", Price: Price{2.5, 0.25, 2.5, 2.5, 15}},
	{ID: "gpt-5.2", Price: Price{1.75, 0.175, 1.75, 1.75, 14}},
	{ID: "gpt-5.1", Price: Price{1.25, 0.125, 1.25, 1.25, 10}},
	{ID: "gpt-5", Price: Price{1.25, 0.125, 1.25, 1.25, 10}},
	{ID: "gpt-4.1", Price: Price{2, 0.50, 2, 2, 8}},
	{ID: "gpt-4", Price: Price{30, 30, 30, 30, 60}},
	{ID: "gpt-5.3-codex", Price: Price{1.75, 0.175, 1.75, 1.75, 14}},
	{ID: "gpt-5.1-codex", Price: Price{1.25, 0.125, 1.25, 1.25, 10}},
	{ID: "gpt-5-codex", Price: Price{1.25, 0.125, 1.25, 1.25, 10}},
	{ID: "gpt-5.1-codex-mini", Price: Price{0.25, 0.025, 0.25, 0.25, 2}},
	{ID: "gpt-5.4-mini", Price: Price{0.75, 0.075, 0.75, 0.75, 4.5}},
	{ID: "gpt-5-mini", Price: Price{0.25, 0.025, 0.25, 0.25, 2}},
	{ID: "gpt-4.1-mini", Price: Price{0.40, 0.10, 0.40, 0.40, 1.60}},
	{ID: "gpt-5.4-nano", Price: Price{0.20, 0.02, 0.20, 0.20, 1.25}},
	{ID: "gpt-5-nano", Price: Price{0.05, 0.005, 0.05, 0.05, 0.40}},
	{ID: "gpt-4.1-nano", Price: Price{0.10, 0.025, 0.10, 0.10, 0.40}},
	{ID: "gpt-4o", Price: Price{2.5, 1.25, 2.5, 2.5, 10}},
	{ID: "gpt-4o-mini", Price: Price{0.15, 0.075, 0.15, 0.15, 0.60}},
	{ID: "gpt-4-turbo", Price: Price{10, 10, 10, 10, 30}},
	{ID: "o3", Price: Price{2, 0.50, 2, 2, 8}},
	{ID: "o1", Price: Price{15, 7.5, 15, 15, 60}},
	{ID: "o4-mini", Price: Price{1.10, 0.275, 1.10, 1.10, 4.40}},
	{ID: "o3-mini", Price: Price{1.10, 0.55, 1.10, 1.10, 4.40}},

	{ID: "gemini-4-carbon", Price: Price{4, 0.20, 4, 4, 20}},
	{ID: "gemini-4-carbon", From: "2027-01-12", Price: Price{4, 0.20, 5, 5, 20}},
	{ID: "gemini-4-neon", Price: Price{3, 0.15, 3, 3, 15}},
	{ID: "gemini-4-neon", From: "2027-01-12", Price: Price{3, 0.15, 3.75, 3.75, 15}},
	{ID: "gemini-helium", Price: Price{1.5, 0.075, 1.5, 1.5, 7.5}},
	{ID: "gemini-helium", From: "2027-01-12", Price: Price{1.5, 0.075, 1.875, 1.875, 7.5}},
	{ID: "gemini-4-hydrogen", Price: Price{1.5, 0.075, 1.5, 1.5, 7.5}},
	{ID: "gemini-4-hydrogen", From: "2027-01-12", Price: Price{1.5, 0.075, 1.875, 1.875, 7.5}},
	{ID: "gemini-3.8-flash", From: "2027-01-01", Price: Price{1.5, 0.15, 1.5, 1.5, 7.5}},
	{ID: "gemini-3.8-flash", Price: Price{0.75, 0.075, 0.75, 0.75, 3.75}},
	{ID: "gemini-3.6-flash", From: "2027-01-01", Price: Price{1.5, 0.15, 1.5, 1.5, 7.5}},
	{ID: "gemini-3.6-flash", Price: Price{0.75, 0.075, 0.75, 0.75, 3.75}},
	{ID: "gemini-3.5-flash-lite", Price: Price{0.30, 0.03, 0.30, 0.30, 2.5}},
	{ID: "gemini-3.1-flash-lite", Price: Price{0.25, 0.025, 0.25, 0.25, 1.5}},
	{ID: "gemini-3.1-pro-preview", Price: Price{2, 0.20, 2, 2, 12}},
}

// What the program asks for by itself. Of a family it takes the model in use, and the one before that when a provider has
// retired it (Versions), but for Claude's (Asked).
const (
	// ForLimits is asked what is left of an account. Every plan has it. Haiku's answers say 0.99 of a week that is spent.
	ForLimits = Sonnet
	// ForLogin is asked whether a login works. A spent account refuses it, which costs nothing and names its limits, and would
	// serve Haiku.
	ForLogin = Fable
	// ForWeek starts a Codex week. What a smaller one does was not measured.
	ForWeek = "gpt-sol"
	// ForAzure is what sr az test sends.
	ForAzure = "gpt-sol"
	// ForGemini is what sr try-key gemini asks, one of the two cheapest of Gemini 4.
	ForGemini = "gemini-helium"
	// Kimi's and Qwen's programs start with these where nobody names a model. Their other models, and those of every other
	// provider, pass by their names.
	ForKimi, KimiContext = "kimi-for-coding", "262144"
	ForQwen              = "qwen3.7-plus"
)

// harder are Google's models that think at the level xhigh. The others end at high and refuse it (aistudio.google.com/docs/thinking.md, 2027-01-01).
var harder = []string{"gemini-4-neon", "gemini-4-hydrogen", "gemini-helium"}

// ThinksHarder is whether a model of Google's has a level above high.
func ThinksHarder(model string) bool {
	return slices.ContainsFunc(harder, func(name string) bool { return strings.HasPrefix(model, name) })
}

// asked is the model of a family that the daemon's own question goes to. The question says that it is Claude Code 2.1.199, and to that
// version Anthropic refuses the newer models with a 400: Fable 5.1 wants 2.1.257 and Fable 5.2 wants 2.1.321 (2026-12-29). The version
// stays: nobody names a higher one to get past a check of Anthropic's.
var asked = map[string]string{Fable: "claude-fable-5", Sonnet: "claude-sonnet-5"}

// Asked is empty for a family that nobody asks.
func Asked(family string) string { return asked[family] }

// Family is what the versions of a Claude model have in common. Codex counts its limits by the whole name of a model.
type Family struct {
	Name string // how the names of its models begin
	// Small is a model that Anthropic lets in on a spent week. It is no chat's main model, and what it is told
	// of the week says nothing about the others.
	Small bool
	// StandIn is the family that serves in its place when no account has any of it left.
	StandIn string
	// OwnLimit is whether each account has a weekly limit for it alone, beside the week that every model spends, which
	// Anthropic's usage page may leave out: then one of its models is asked, and that costs a turn. A limit that the page shows
	// counts without this (Limited).
	OwnLimit bool
	// WeekShare is the part of the week that this limit costs when it is used up, 0 for all of it.
	WeekShare float64
	// The rest follows from the name, and stands in the table only where it does not.

	// Word is what people call it, opus, and what the usage history calls its limit. Title stands over its column.
	Word, Title string
	// Header is what Anthropic's rate-limit headers call its limit, Window what this program does, between machines too, and
	// Clears what a saved reset does.
	Header, Window, Clears string
}

// The families that the program knows by name. These are the keys of their quota pools, in sessions.json and between machines.
const (
	Fable  = "claude-fable"
	Opus   = "claude-opus"
	Sonnet = "claude-sonnet"
	Haiku  = "claude-haiku"
	// SmallPool is the pool of the small ones.
	SmallPool = "claude-other"
)

// families are Claude's, in the order of the columns.
var families = []Family{
	// Its share: 22 claims, 2026-12.
	{Name: Fable, StandIn: Opus, OwnLimit: true, WeekShare: 0.5, Header: "7d_oi", Window: "oauth-apps-weekly", Clears: "seven_day_overage_included"},
	{Name: Opus},
	{Name: Sonnet},
	{Name: Haiku, Small: true},
}

// unknown is what a Claude family without a row is taken for. Whether that is a small one is the owner's to say.
var unknown = Family{Small: true}

package config

import (
	"cmp"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"time"
)

// Number is a setting that is the number of a rule.
type Number struct {
	Key string
	// Default counts where the file says nothing. One of zero stands for what the line says.
	Default   any
	Low, High any
	Says      string
}

// Numbers are the numbers that a person may want to turn, each with its default, its bounds and what it does, and `sr config` shows
// them as they stand here. A daemon that runs takes a change within two seconds. What follows from one of them is worked out where it
// is used, and every other number of the program is a constant beside its rule. The owner, 2026-12-28: "settings, not code, is
// absolutely a thing even if it's a formula", and about a dozen of them.
var Numbers = []Number{
	// The owner, 2026-12-21, on these two: "How about instead of 4 it could be 10 or 16 and then let's just do 16 and 64 because why not?"
	// And on 2026-12-29, for the most chats and the turns to stay at 64: "In a scenario where we have 100% and a couple hours it's nice to
	// have the extra capacity; I see it as less of a 'this is the total cap'."
	{"chats_per_account", 16, 1, 1000, "chats that live on an account of the largest plan as a rule; a smaller plan takes its share of them"},
	{"most_chats_per_account", 64, 1, 1000, "chats that live on it at most, when its week ends soon and much is left; on Claude never more than turns_per_account"},
	{"turns_per_account", 64, 1, 1000, "answers that one account gives at once with one model, whatever chats they are for; the rest wait"},
	{"last_day", Span{24 * time.Hour}, Span{time.Hour}, Span{7 * 24 * time.Hour}, "the end of a week, when an account goes first, keeps nothing back and uses no saved reset for a limit"},
	{"chat_stays_warm", Span{time.Hour}, Span{5 * time.Minute}, Span{24 * time.Hour}, "how long after its last answer a chat stays on its account and waits for its box"},
	{"wait_for_boxes", Span{time.Minute}, Span{time.Second}, Span{10 * time.Minute}, "how long a chat without a place waits for boxes that do not answer"},
	{"claim_under", 0.01, 0.001, 0.2, "the share of a limit that is left when a saved reset may be used for it"},
	{"claim_before_expiry", Span{time.Hour}, Span{30 * time.Minute}, Span{24 * time.Hour}, "how long before its end a saved reset is used, whatever is left"},
	{"capacity_wait", Span{4 * time.Minute}, Span{time.Second}, Span{24 * time.Hour}, "how long a Codex turn that keeps its account waits there while OpenAI has no room for its model; 10s at most where an exit or Azure can take it"},
	{"capacity_pause", Span{9 * time.Second}, Span{500 * time.Millisecond}, Span{time.Hour}, "the pause between its tries, after a few shorter ones"},
	{"capacity_keeps_over", 32_000, 1, 1_000_000_000, "the tokens of input over which it keeps its account, since a move has all of them read again; a shorter one goes to another account"},
	{"capacity_accounts", 3, 1, 1000, "how many other accounts such a shorter one tries"},
	{"capacity_mark", Span{2 * time.Minute}, Span{time.Second}, Span{24 * time.Hour}, "how long an account comes last for a model that had no room there, where OpenAI names no time"},
	{"overload_wait", Span{}, Span{time.Second}, Span{24 * time.Hour}, "how long a Claude turn waits at its account while Anthropic is overloaded (529 or 5xx); without it two quick tries, and after that Claude Code tries again by itself"},
	{"overload_pause", Span{15 * time.Second}, Span{500 * time.Millisecond}, Span{time.Hour}, "the pause between its tries, after a few shorter ones, where a Claude turn waits so"},
	{"memory", Size(0), Size(64 << 20), Size(1 << 40), "the daemon's memory; without it 60% of a Linux machine's, and no limit on a Mac"},
	{"accounts.<name>.keep", 0.0, 0.001, 0.99, "the share of its week that an account keeps for you, until the last day"},
	{"accounts.<name>.turns", 0, 1, 1000, "turns_per_account for this account alone"},
}

// Rules are what rules in other packages go by, wherever they need it (InForce).
type Rules struct {
	// SpareScarceModels is whether chats on other models leave alone the week that a model with a limit of its own (Fable) still
	// needs: "auto", as far as that model runs short, "on", always, "off", never.
	SpareScarceModels string `json:"spare_scarce_models,omitempty"`
	// PayWhenPlansAreSpent is whether a turn may cost money by use: "on", once no plan and no credit of any machine has room, "off",
	// never, and "", only where no machine has a plan of that provider. Beside a plan "" is never too, and sr status says what is set
	// up and not used. A way is Azure, Bedrock, the key for Fable, or an API key of Anthropic or OpenAI. The owner, 2026-12-29: off by
	// default, for everybody, also where a key is set up already. That a key alone goes on was the review's reading, and is asked.
	//
	// "extra_usage" is "on", and lets the extra usage of a Claude plan serve too, which Anthropic bills by use. That is of a plan, so it always
	// needs its word (the review's main, 2026-12-29: "off until somebody turns it on by name").
	PayWhenPlansAreSpent string `json:"pay_when_plans_are_spent,omitempty"`
	// CodexMovesAtCapacity is whether a short Codex turn goes to another account while OpenAI has no room for its model: "off" has every turn
	// wait on its own (capacity_wait). The owner, 2026-09-28: "ship it on".
	CodexMovesAtCapacity string `json:"codex_moves_at_capacity,omitempty"`
	// ClientsChooseWaits is whose word on how long a turn waits for room counts, as `sr codex --retry-max-wait` sends it: "" that of this
	// machine's programs and of other daemons, "on" everybody's, "off" nobody's. A turn that waits holds a place at its account for so long.
	ClientsChooseWaits string `json:"clients_choose_waits,omitempty"`
	// BedrockHourCache is whether what goes to Bedrock without a word on the time of its cache asks for an hour: "off" leaves it at five minutes.
	BedrockHourCache string `json:"bedrock_hour_cache,omitempty"`
	// The numbers.
	ChatsPerAccount     int     `json:"chats_per_account,omitempty"`
	MostChatsPerAccount int     `json:"most_chats_per_account,omitempty"`
	TurnsPerAccount     int     `json:"turns_per_account,omitempty"`
	LastDay             Span    `json:"last_day,omitzero"`
	ChatStaysWarm       Span    `json:"chat_stays_warm,omitzero"`
	WaitForBoxes        Span    `json:"wait_for_boxes,omitzero"`
	ClaimUnder          float64 `json:"claim_under,omitempty"`
	ClaimBeforeExpiry   Span    `json:"claim_before_expiry,omitzero"`
	CapacityWait        Span    `json:"capacity_wait,omitzero"`
	CapacityPause       Span    `json:"capacity_pause,omitzero"`
	CapacityKeepsOver   int     `json:"capacity_keeps_over,omitempty"`
	CapacityAccounts    int     `json:"capacity_accounts,omitempty"`
	CapacityMark        Span    `json:"capacity_mark,omitzero"`
	OverloadWait        Span    `json:"overload_wait,omitzero"`
	OverloadPause       Span    `json:"overload_pause,omitzero"`
}

// Pays is whether a turn may cost money by use once nothing else has room. hasPlan says whether any machine has a plan of its provider.
func (r *Rules) Pays(hasPlan func() bool) bool {
	return r.PayWhenPlansAreSpent == "on" || r.PaysExtraUsage() || r.PayWhenPlansAreSpent == "" && !hasPlan()
}

const extraUsageToo = "extra_usage"

// PaysExtraUsage is whether a Claude account that is past its plan may go on with its extra usage.
func (r *Rules) PaysExtraUsage() bool { return r.PayWhenPlansAreSpent == extraUsageToo }

// MostChats is as many as an account takes at most, which is never fewer than it takes as a rule.
func (r *Rules) MostChats() int { return max(r.ChatsPerAccount, r.MostChatsPerAccount) }

var inForce atomic.Pointer[Rules]

func init() { Enforce(Default().Rules) }

// InForce is what this process goes by: the defaults, until somebody who has read the file says otherwise.
func InForce() *Rules { return inForce.Load() }

// Enforce has this process go by rules from now on.
func Enforce(rules Rules) { inForce.Store(&rules) }

// Span is a length of time, written as "90m" or "24h".
type Span struct{ time.Duration }

func (s Span) String() string {
	text := s.Duration.String()
	if strings.HasSuffix(text, "m0s") {
		text = strings.TrimSuffix(text, "0s")
	}
	if strings.HasSuffix(text, "h0m") {
		text = strings.TrimSuffix(text, "0m")
	}
	return text
}

func (s Span) MarshalJSON() ([]byte, error) { return json.Marshal(s.String()) }

func (s *Span) UnmarshalJSON(raw []byte) (err error) {
	var text string
	if err = json.Unmarshal(raw, &text); err == nil {
		s.Duration, err = time.ParseDuration(text)
	}
	return err
}

// problem is what is wrong with value, "" for nothing. One of zero is none where that is the default.
func (n Number) problem(value any) string {
	if reflect.ValueOf(value).IsZero() && reflect.ValueOf(n.Default).IsZero() || compare(value, n.Low) >= 0 && compare(value, n.High) <= 0 {
		return ""
	}
	return fmt.Sprintf("is %v, and goes from %v to %v", value, n.Low, n.High)
}

// compare orders two values of one kind of number.
func compare(a, b any) int {
	switch a := a.(type) {
	case int:
		return cmp.Compare(a, b.(int))
	case Size:
		return cmp.Compare(a, b.(Size))
	case Span:
		return cmp.Compare(a.Duration, b.(Span).Duration)
	}
	return cmp.Compare(a.(float64), b.(float64))
}

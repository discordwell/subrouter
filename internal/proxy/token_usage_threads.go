package proxy

import (
	"time"

	"github.com/discordwell/subrouter/internal/tokencount"
)

// Cache rebuilds (PATCHES §119): a turn that wrote more of the prompt cache
// than it read wrote most of its prompt again. The recorder remembers each
// thread's last turn, so it can name why.

const (
	// tokenUsageCacheLongLife and tokenUsageCacheShortLife are the two
	// lifetimes Anthropic gives a prompt cache entry.
	tokenUsageCacheLongLife  = time.Hour
	tokenUsageCacheShortLife = 5 * time.Minute
)

// tokenUsageThread is one thread's latest turn: a session's main thread, or
// one subagent of it (X-Claude-Code-Agent-Id).
type tokenUsageThread struct {
	// started is when the turn was sent. A cache entry's lifetime runs from
	// the start of the request that wrote or read it.
	started time.Time
	account string
	// servedModel is the model that answered, without :fast;
	// requestedModel is the one the client asked for, before any rewrite.
	servedModel    string
	requestedModel string
}

// tokenUsageThreadTurn is one turn beside its thread's latest turn.
type tokenUsageThreadTurn struct {
	// tracked is a turn with a session that lasts across turns; known, one
	// whose thread the memory holds, in last.
	tracked, known bool
	last, this     tokenUsageThread
	// fiveMinuteOnly is a turn all of whose cache writes were 5-minute ones.
	fiveMinuteOnly bool
}

func (turn tokenUsageThreadTurn) idle() time.Duration {
	return turn.this.started.Sub(turn.last.started)
}

// Whose doing a rebuild was.
const (
	tokenUsageByClient    = "client"
	tokenUsageBySubrouter = "subrouter"
	tokenUsageByUnknown   = "unknown"
)

type tokenUsageRebuildCause struct {
	name, whose string
	matches     func(tokenUsageThreadTurn) bool
}

// tokenUsageRebuildCauses names why a turn rebuilt the cache. The first that
// matches is the cause; the last matches every turn.
var tokenUsageRebuildCauses = [...]tokenUsageRebuildCause{
	{"untracked", tokenUsageByUnknown, func(turn tokenUsageThreadTurn) bool { return !turn.tracked }},
	// A new session, a subagent's first turn, or the first since the
	// daemon started or forgot the thread.
	{"first", tokenUsageByClient, func(turn tokenUsageThreadTurn) bool { return !turn.known }},
	{"switch", tokenUsageBySubrouter, func(turn tokenUsageThreadTurn) bool {
		return turn.this.account != turn.last.account && turn.idle() <= tokenUsageCacheLongLife
	}},
	// The client asked for the same model and another answered: subrouter's
	// own model rewrite began or ended (§11, §71, §116).
	{"substitution", tokenUsageBySubrouter, func(turn tokenUsageThreadTurn) bool {
		return turn.this.servedModel != turn.last.servedModel && turn.this.requestedModel == turn.last.requestedModel
	}},
	{"model", tokenUsageByClient, func(turn tokenUsageThreadTurn) bool {
		return turn.this.requestedModel != turn.last.requestedModel
	}},
	{"expired", tokenUsageByClient, func(turn tokenUsageThreadTurn) bool {
		return turn.idle() > tokenUsageCacheLongLife || turn.fiveMinuteOnly && turn.idle() > tokenUsageCacheShortLife
	}},
	// A warm thread on the same account and model: the client changed its
	// prompt's prefix (compaction, an edited system prompt, tools or
	// history, a fast/standard toggle), or the provider dropped the cache.
	{"other", tokenUsageByClient, func(tokenUsageThreadTurn) bool { return true }},
}

func tokenUsageRebuildCauseOf(turn tokenUsageThreadTurn) string {
	for _, cause := range tokenUsageRebuildCauses {
		if cause.matches(turn) {
			return cause.name
		}
	}
	return ""
}

// tokenUsageRebuilt reports a turn that wrote more of the prompt cache than
// it read. Only Anthropic's usage names cache writes this way, so a Codex
// turn never is one.
func tokenUsageRebuilt(usage tokencount.Usage, ok bool) bool {
	return ok && usage.AnthropicShaped && usage.CacheWriteInputTokens > usage.CachedInputTokens
}

// noteThreadLocked remembers a successful turn as its thread's latest, and
// returns the cause of a rebuild, "" for a turn that is not one. The caller
// holds mu.
func (t *TokenUsageRecorder) noteThreadLocked(turn tokenUsageTurn, this tokenUsageThread, usage tokencount.Usage, ok bool) string {
	seen := tokenUsageThreadTurn{
		tracked: turn.sessionKey != "",
		this:    this,
		fiveMinuteOnly: usage.CacheWrite5mInputTokens > 0 &&
			usage.CacheWrite5mInputTokens == usage.CacheWriteInputTokens,
	}
	if seen.tracked {
		key := turn.sessionKey + "\x00" + turn.agentID
		if last := t.threads.get(key); last == nil {
			t.threads.put(key, this)
		} else {
			seen.known, seen.last = true, *last
			// A turn that finishes after a later one leaves the later one
			// as the thread's latest.
			if !this.started.Before(last.started) {
				*last = this
			}
		}
	}
	if !tokenUsageRebuilt(usage, ok) {
		return ""
	}
	return tokenUsageRebuildCauseOf(seen)
}

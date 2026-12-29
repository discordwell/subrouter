package relay

import (
	"bytes"
	"time"

	"github.com/discordwell/subrouter/internal/config"
)

// cacheLasts is how long a chat's prompt cache lives after its last answer, on
// the account that gave it and on no other. It is how long a place is kept, too.
func cacheLasts() time.Duration { return config.InForce().ChatStaysWarm.Duration }

// shortCacheLasts is the same for one that asks for no more.
const shortCacheLasts = 5 * time.Minute

// CacheGone is whether the prompt cache of a chat is gone, by its last answer and by
// the cache that this turn of it asks for. A turn that asks for none, as each of
// Codex, tells nothing, and so has the hour (the owner, 2026-12-25). The time is the
// wall clock's: the cache runs out while a laptop sleeps, too.
func CacheGone(answered time.Time, body []byte) bool {
	since := time.Since(answered)
	return since >= cacheLasts() || since >= shortCacheLasts && asksForTheShortCache(body)
}

// asksForTheShortCache: the body marks what is to be cached, and nothing of it for the
// hour. A quote inside a text has a backslash before it, so only the request's own
// marks are found.
func asksForTheShortCache(body []byte) (short bool) {
	for {
		_, after, found := bytes.Cut(body, []byte(`"cache_control"`))
		if !found {
			return short
		}
		mark, rest, _ := bytes.Cut(after, []byte("}"))
		if body = rest; bytes.HasPrefix(bytes.TrimLeft(mark, ": \t\r\n"), []byte("{")) {
			if short = true; bytes.Contains(mark, []byte(`"1h"`)) {
				return false
			}
		}
	}
}

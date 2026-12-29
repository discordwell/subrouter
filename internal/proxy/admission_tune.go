package proxy

import (
	"time"

	"github.com/discordwell/subrouter/internal/config"
)

// How many turns of one model run at once on an account. Hardly a provider publishes such a number, and each refuses what is above
// it (tooManyAtOnce). So the gate asks nobody to wait before that has happened: every turn runs that comes, up to
// turns_per_account. After such an answer it lets a quarter fewer run than ran then, and one more again each half minute once none has
// come for two. A restart forgets that, and the next refusal says it again.
const (
	// takesLowest is under which what an account takes never falls.
	takesLowest = 4
	// takesQuiet is how long after the last refusal it rises by one, and takesStep how often after that.
	takesQuiet = 2 * time.Minute
	takesStep  = 30 * time.Second
	// takesHold is the least time between two falls, so that one burst of refusals to turns that already ran counts once.
	takesHold = 10 * time.Second
)

// takes is how many turns the bucket runs at once at now, and when that rises next, zero at its limit.
func (b *admissionBucket) takes(now time.Time) (turns int, rises time.Time) {
	if b.found == 0 {
		return b.limit, time.Time{}
	}
	steps := 0
	if quiet := now.Sub(b.refused) - takesQuiet; quiet >= 0 {
		steps = 1 + int(quiet/takesStep)
	}
	if turns = b.found + steps; turns >= b.limit {
		return b.limit, time.Time{}
	}
	return turns, b.refused.Add(takesQuiet + time.Duration(steps)*takesStep)
}

// refuse takes in that key ran too many turns at now, and logs when the bucket takes fewer for it. How many ran says more of the
// account than what it was allowed, which may be a number that nobody has come near. Fewer than the usual chats prove little: the
// worker before this one may still run as many there. One refusal more costs seconds, and a number that is too low minutes.
func (a *admissionControl) refuse(key admissionKey, now time.Time) {
	a.mu.Lock()
	bucket := a.bucketLocked(key)
	was, _ := bucket.takes(now)
	bucket.found, bucket.refused = was, now
	if now.Sub(bucket.lowered) >= takesHold {
		ran := min(was, max(bucket.active, config.InForce().ChatsPerAccount))
		bucket.found, bucket.lowered = min(was, max(takesLowest, ran-max(1, ran/4))), now
	}
	takes := bucket.found
	a.mu.Unlock()
	if takes < was {
		a.log().Info("admission limit lowered", "provider", key.provider, "account", key.account, "model", key.model, "from", was, "to", takes)
	}
}

//go:build edge

package edge

import (
	"fmt"
	"sync"
)

// The promises of docs/design/promises.md, by the anchors of that page.
const (
	warmChatStays         = "warm-chat-stays"
	ownOutageMovesNothing = "own-outage-moves-nothing"
	servedWhileAnyoneCan  = "served-while-anyone-can"
	outageWaitedOut       = "outage-waited-out"
	answerWhole           = "answer-whole"
	refreshTokenOnce      = "refresh-token-once"
	loginSurvivesCommands = "login-survives-commands"
	ownLoginUntouched     = "own-login-untouched"
	loginsStayHere        = "logins-stay-here"
	fableLast             = "fable-last"
	nothingInternalLeaks  = "nothing-internal-leaks"
	pooledLikePlain       = "pooled-like-plain"
	silentBox             = "silent-box"
	resetOnceNeverLapses  = "reset-once-never-lapses"
	nothingSpentUnasked   = "nothing-spent-unasked"
	beginsWhereNamed      = "begins-where-it-was-named"
	haikuOnSpentWeek      = "haiku-on-spent-week"
	weekSpentToTheEnd     = "week-spent-to-the-end"
	pinServedOrRefused    = "pin-served-or-refused"
	pinnedOnlyUntouched   = "pinned-only-untouched"
	burstFits             = "burst-fits"
	holdoutKept           = "holdout-kept"
	noTokenNoService      = "no-token-no-service"
	refusalNamesAll       = "refusal-names-all"
	shownAsTold           = "shown-as-told"
	updateWithoutAGap     = "update-without-a-gap"
	bytesAsSent           = "bytes-as-sent"
	oneRealTurnFirst      = "one-real-turn-first"
	paidLast              = "paid-last"
)

// Broken is a promise that did not hold, and where.
type Broken struct{ Promise, What string }

// Judge collects what broke in one world or scenario. It knows no rule of the program's inside.
//
// A judge may only watch. Whatever draws a random number, sleeps or starts a goroutine in a world changes what comes after
// it, and creating a map draws one: on 2026-12-23 a map in World.judged moved an agent's wait from 147 seconds to 141.
type Judge struct {
	mu     sync.Mutex
	broken []Broken
}

func (j *Judge) broke(promise, format string, args ...any) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.broken = append(j.broken, Broken{promise, fmt.Sprintf(format, args...)})
}

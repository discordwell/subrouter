//go:build edge

package edge

import (
	"fmt"
	"sync"
)

// The promises of docs/design/promises.md, by the anchors of that page.
const (
	warmChatStays        = "warm-chat-stays"
	servedWhileAnyoneCan = "served-while-anyone-can"
	outageWaitedOut      = "outage-waited-out"
	answerWhole          = "answer-whole"
	refreshTokenOnce     = "refresh-token-once"
	fableLast            = "fable-last"
	nothingInternalLeaks = "nothing-internal-leaks"
	silentBox            = "silent-box"
	resetOnceNeverLapses = "reset-once-never-lapses"
	haikuOnSpentWeek     = "haiku-on-spent-week"
	pinServedOrRefused   = "pin-served-or-refused"
	burstFits            = "burst-fits"
	holdoutKept          = "holdout-kept"
	noTokenNoService     = "no-token-no-service"
	refusalNamesAll      = "refusal-names-all"
)

// Broken is a promise that did not hold, and where.
type Broken struct{ Promise, What string }

// Judge collects what broke in one world or scenario. It knows no rule of the program's inside.
type Judge struct {
	mu     sync.Mutex
	broken []Broken
}

func (j *Judge) broke(promise, format string, args ...any) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.broken = append(j.broken, Broken{promise, fmt.Sprintf(format, args...)})
}

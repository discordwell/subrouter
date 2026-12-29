package proxy

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/session"
)

// What a supervisor judges a new build by (cmd/subrouter/trial.go): what this daemon itself did to its callers, and nothing that a
// provider, a box or a person did. Here each turn is counted by whose doing its end was, and Judge says what that shows of a build.

// LateAfter is how long a daemon may keep a turn itself before its answer begins. What others take of the wait does not count.
const LateAfter = 10 * time.Second

// outcome is what became of a turn, and by whose doing.
type outcome string

const (
	turnServed    outcome = "served"     // its answer began, or ended well
	turnRefused   outcome = "refused"    // this daemon said no by itself: 5xx of its own
	turnBarred    outcome = "barred"     // it said so at the door: 401, 403, 404
	turnUnplaced  outcome = "no_account" // it knew no account for the turn
	turnLate      outcome = "late"       // it kept the turn itself for LateAfter
	turnBroken    outcome = "broken"     // it ended an answer, or a socket under a turn, that nobody else had ended
	turnWrong     outcome = "wrong"      // the request was called wrong, by the provider or by this daemon: any other 4xx
	turnElsewhere outcome = "elsewhere"  // a provider or a box said no, or nothing, or nobody had room
	turnSentOn    outcome = "sent_on"    // the front that brought it was told which box answers it, and goes there
)

// Caller is a chat at one path, or an address where a request names no chat, and what became of its turns.
type Caller struct {
	ID     string          `json:"id"`    // a hash of its login, its chat and the path
	Login  string          `json:"login"` // a hash of the login that it shows
	Path   string          `json:"path"`
	Last   outcome         `json:"last,omitempty"`     // of its last turn that nobody else failed
	InARow int             `json:"in_a_row,omitempty"` // turns that did not go well, up to that one
	Turns  map[outcome]int `json:"turns"`              // how many ended so
	Seen   time.Time       `json:"seen"`
	badly  bool            // the last answer that began well did not end so, and the next one counts only once it has ended
}

// keptFor counts a turn that the daemon has kept itself for so long, and one that it keeps for a minute as six.
func (c *Caller) keptFor(kept time.Duration, now time.Time) {
	c.count(turnLate, now)
	c.InARow += int(kept/LateAfter) - 1
}

func (c *Caller) count(what outcome, now time.Time) {
	c.Turns[what]++
	c.Seen = now
	switch what {
	case turnElsewhere, turnSentOn:
		return
	case turnServed:
		c.InARow = 0
	default:
		c.InARow++
	}
	c.Last = what
}

// turnBook counts the turns of a worker by their callers. A caller chooses its login, its chat and its path, so only so many are kept,
// and one that was never served goes first.
type turnBook struct {
	mu      sync.Mutex
	callers map[string]*Caller
	waiting map[*trafficRecord]bool // without an answer so far
}

const callersKept = 2048

// newTrafficRecord says whose request it is. A login that is not shown is another one at the public address, where nobody is served
// without.
func newTrafficRecord(stats *TrafficStats, r *http.Request) (*http.Request, *trafficRecord) {
	record := &trafficRecord{stats: stats, came: time.Now(), progress: progressOf(r.Context())}
	if record.progress == nil { // this listener watches no request
		record.progress = &requestProgress{started: record.came, since: record.came, phase: phaseRouting}
		r = r.WithContext(context.WithValue(r.Context(), requestProgressKey{}, record.progress))
	}
	hash := func(of ...string) string {
		sum := sha256.Sum256([]byte(strings.Join(of, "\n")))
		return hex.EncodeToString(sum[:8])
	}
	team, _ := r.Context().Value(teamOf{}).(string) // its key is no longer in the request
	login := hash(cmp.Or(team, r.Header.Get("Authorization")), r.Header.Get("X-Api-Key"), map[bool]string{true: "public"}[r.TLS != nil])
	record.caller = Caller{Login: login, Path: r.URL.Path, ID: hash(login, cmp.Or(session.ExtractRoutingID(r), clientRemoteIP(r)), r.URL.Path)}
	return r, record
}

// of is the caller of a request. It wants mu held.
func (b *turnBook) of(record *trafficRecord) *Caller {
	if known := b.callers[record.caller.ID]; known != nil {
		return known
	}
	if len(b.callers) >= callersKept {
		oldest := slices.MinFunc(slices.Collect(maps.Values(b.callers)), func(a, b *Caller) int {
			return cmp.Or(cmp.Compare(min(1, a.Turns[turnServed]), min(1, b.Turns[turnServed])), a.Seen.Compare(b.Seen))
		})
		delete(b.callers, oldest.ID)
	}
	caller := record.caller
	caller.Turns = map[outcome]int{}
	b.callers[caller.ID] = &caller
	return &caller
}

func (b *turnBook) asked(record *trafficRecord) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.waiting == nil {
		b.callers, b.waiting = map[string]*Caller{}, map[*trafficRecord]bool{}
	}
	b.waiting[record] = true
}

// forget: it was no turn. The opening of a socket is none.
func (b *turnBook) forget(record *trafficRecord) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.waiting, record)
}

// begins counts a request whose answer begins. status is 0 for one whose client left before.
func (b *turnBook) begins(record *trafficRecord, status int, header http.Header) {
	how := outcome("")
	if status != 0 {
		how = record.outcome(status, header)
	}
	b.becomes(record, how)
}

// becomes counts a turn as its answer begins, whole or not, so that nobody has to wait for the end of a long one. Only the first word
// on it counts. how is "" for one whose client left before.
func (b *turnBook) becomes(record *trafficRecord, how outcome) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.waiting[record] {
		return
	}
	delete(b.waiting, record)
	now := time.Now()
	switch kept := record.progress.kept(now); {
	case kept >= LateAfter:
		record.begun = turnLate
		b.of(record).keptFor(kept, now)
		return
	case how != "":
		record.begun = how
	case now.Sub(record.came) >= LateAfter:
		record.begun = turnElsewhere
	default:
		return
	}
	caller := b.of(record)
	if record.open = how == turnServed && caller.badly; !record.open {
		caller.count(record.begun, now)
	}
}

// ends is how an answer that began well ended, or "" where its client left.
func (b *turnBook) ends(record *trafficRecord, how outcome) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if how == "" || record.begun != turnServed && (how != turnBroken || record.begun == turnBroken) {
		return
	}
	caller := b.of(record)
	if record.begun == turnServed && !record.open {
		caller.Turns[turnServed]--
	}
	caller.badly = how != turnServed
	caller.count(how, time.Now())
}

// Callers are those of this worker. One that waits for its answer counts as if that began now, once it has waited for LateAfter.
func (t *TrafficStats) Callers() []Caller {
	if t == nil {
		return nil
	}
	b, now := &t.turns, time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	for record := range b.waiting {
		if now.Sub(record.came) >= LateAfter {
			b.of(record) // which may be its first turn
		}
	}
	all := make(map[string]*Caller, len(b.callers))
	for id, caller := range b.callers {
		is := *caller
		is.Turns = maps.Clone(is.Turns) // the counting goes on
		all[id] = &is
	}
	for record := range b.waiting {
		caller := all[record.caller.ID]
		if now.Sub(record.came) < LateAfter || caller == nil {
			continue
		}
		if kept := record.progress.kept(now); kept >= LateAfter {
			caller.keptFor(kept, now)
		} else {
			caller.count(turnElsewhere, now)
		}
	}
	callers := make([]Caller, 0, len(all))
	for _, caller := range all {
		callers = append(callers, *caller)
	}
	return callers
}

// outcome is what a caller got as its answer began.
func (r *trafficRecord) outcome(status int, header http.Header) outcome {
	others, reason := r.upstream.Load() || r.passedOn.Load(), header.Get(subrouterReasonHeader)
	r.progress.mu.Lock()
	letDown := r.progress.letDown
	r.progress.mu.Unlock()
	switch {
	case status < http.StatusBadRequest:
		return turnServed
	case sentOn(status, header):
		return turnSentOn
	case status == http.StatusTooManyRequests, slices.Contains(nobodyHasRoom, reason),
		header.Get(relay.AgainHeader) != "",                               // the front of another machine waits, and brings it again
		reason == relay.ReasonNoAccount && status == http.StatusForbidden: // what is left of the week of a pinned account is its owner's
		return turnElsewhere
	case others && (status >= http.StatusInternalServerError || slices.Contains(aboutTheAccount, status)):
		return turnElsewhere
	case !others && !letDown && (reason == relay.ReasonNoAccount || reason == relay.ReasonNotHeld):
		return turnUnplaced
	case letDown && (status >= http.StatusInternalServerError || status == http.StatusForbidden || !others && status == http.StatusUnauthorized):
		return turnElsewhere
	case status >= http.StatusInternalServerError:
		return turnRefused
	case !others && slices.Contains([]int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound}, status):
		return turnBarred
	}
	return turnWrong
}

// aboutTheAccount are a provider's answers that a spoiled request does not get: a login that it takes no more, or no money or plan left
// (internal/providers).
var aboutTheAccount = []int{http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden, http.StatusPreconditionFailed}

// nobodyHasRoom are the reasons of refusals that go by what a provider said of its accounts, or by how much the callers send at once.
// Another build would refuse them too.
var nobodyHasRoom = []string{relay.ReasonExhausted, relay.ReasonPaused, relay.ReasonLoginRefused, relay.ReasonLoginUnusable, relay.ReasonAccountLimit,
	admissionReasonQueueFull, codexCapacityReasonModelCapacity, bodyMemoryReason}

// ending is how the answer to a request ended, once its handler is done. torn: that gave up in the middle.
func (r *trafficRecord) ending(torn, clientLeft bool) outcome {
	r.progress.mu.Lock()
	defer r.progress.mu.Unlock()
	switch {
	case r.websocketUpgraded.Load() && !r.carried:
		return turnBroken // it let the socket go before a turn was carried on it
	case clientLeft || r.websocketUpgraded.Load():
		return ""
	case !torn:
		return turnServed
	case r.progress.brokeIt || r.passedOn.Load(): // of a box's answer nobody here knows who broke it off
		return turnElsewhere
	}
	return turnBroken
}

// servedKept is how many answers of ServedBy are kept, about a hundred chats at the paths that they ask.
const servedKept = 512

// ServedBy is whom a build served with their last turn that nobody else failed: by Caller.ID, and for chats that it never saw by their
// login, alone and with the path. before is the same of the build before it, for whoever has not come since.
func ServedBy(callers []Caller, before map[string]bool) map[string]bool {
	served := map[string]bool{}
	note := func(key string, well bool) {
		if _, known := served[key]; !known && len(served) < servedKept {
			served[key] = well
		}
	}
	latest := slices.SortedFunc(slices.Values(callers), func(a, b Caller) int { return b.Seen.Compare(a.Seen) })
	for _, c := range latest {
		if c.Turns[turnServed] > 0 {
			note(c.Login, true)
		}
	}
	for _, c := range latest {
		if c.Last != "" {
			note(c.ID, c.Last == turnServed)
			note(c.Login+c.Path, c.Last == turnServed)
		}
	}
	for key, well := range before {
		note(key, well)
	}
	return served
}

// Verdict is what the page of a build shows of it.
type Verdict struct {
	Fault  error // it has to go
	Serves bool  // somebody who counts got an answer through it
	Turns  int   // of those who count
	Fails  int   // callers that it fails, though they are too few to say that it is the build's doing
	Says   string
}

// tally is what the callers at one path show.
type tally struct {
	came, failing, inARow int // callers whom a build had served before: all, those that this one fails, and their turns in a row
	alike, alikeInARow    int // with those whose own doing it may be as well
	fresh, unheard        int // new chats of a login that was served there: all, and those that this one fails
	served                int // turns
}

const (
	// turnsInARow is how many turns have to go wrong before that says anything.
	turnsInARow = 5
	// alikeCallers is how many have to have the same trouble before it is the build's doing where one alone may have made it himself.
	alikeCallers = 3
)

// Judge says what the page of a build shows, against whom another one had served (ServedBy). It has to go when
//   - it fails itself more than half of those whom that one had served with their last turn, at a path or at all of them, or
//   - nobody at all gets an answer, and three callers or more are refused by it, or were served before and are called wrong by the
//     provider now, whose request it may have spoiled. New chats that it refuses count here too, whose login that build had served
//     there, or
//   - it fails more than half of the new chats itself, and five of them at least.
//
// Whoever had failed before does not count, and nor does a stranger. Where that build said nothing of its callers (served is empty)
// only the second rule holds, for everybody who was let in. Then a wrong request may be the caller's own mistake, and says something
// only once the build has lasted so long that others would have had an answer by now.
func Judge(before SettingsReport, served map[string]bool, page SettingsReport, lasted time.Duration) (is Verdict) {
	total, strangers := map[outcome]int{}, 0
	at, whole := map[string]tally{}, LostSince(before, page) == nil
	for _, c := range page.Callers {
		well, known := served[c.ID]
		wellThere, knownThere := served[c.Login+c.Path]
		itself := c.Turns[turnServed] > 0
		if len(served) > 0 && !served[c.Login] && !itself {
			for _, turns := range c.Turns {
				strangers += turns
			}
			continue
		}
		for what, turns := range c.Turns {
			if turns > 0 {
				total[what] += turns
				is.Turns += turns
			}
		}
		var its tally
		its.served = c.Turns[turnServed]
		fails := slices.Contains([]outcome{turnRefused, turnBarred, turnUnplaced, turnLate, turnBroken}, c.Last) && (c.InARow > 1 || !itself)
		if c.Last == turnUnplaced && !whole { // a person has taken an account away
			fails = false
		}
		if (well || itself) && c.Last != "" {
			its.came = 1
			if fails {
				its.failing, its.inARow = 1, c.InARow
			}
		}
		may := well || itself || !known && wellThere
		if len(served) == 0 {
			may = c.Last != turnBarred
		}
		wrong := c.Last == turnWrong && (well || itself || len(served) == 0 && lasted > LateAfter) // a new chat may have sent it wrong
		if may && (fails && (well || c.Last != turnUnplaced) || wrong) {
			its.alike, its.alikeInARow = 1, c.InARow
		}
		if !known && wellThere && c.Last != "" {
			its.fresh = 1
			if fails && c.Last != turnUnplaced && c.Last != turnBarred {
				its.unheard = 1
			}
		}
		for _, path := range []string{"", c.Path} {
			if path != "" && !knownThere && !itself {
				continue // nobody was ever served there, as where the answer is always 404
			}
			sum := at[path]
			at[path] = tally{sum.came + its.came, sum.failing + its.failing, sum.inARow + its.inARow,
				sum.alike + its.alike, sum.alikeInARow + its.alikeInARow, sum.fresh + its.fresh, sum.unheard + its.unheard, sum.served + its.served}
		}
	}
	is.Serves, is.Fails, is.Says = total[turnServed] > 0, at[""].failing, turnWords(total, strangers)
	for _, path := range slices.Sorted(maps.Keys(at)) {
		where, sum := "", at[path]
		if path != "" {
			where = " at " + path
		}
		if sum.inARow >= turnsInARow && 2*sum.failing > sum.came {
			is.Fault = fmt.Errorf("it fails %d of %d callers who had been served%s (it %s)", sum.failing, sum.came, where, is.Says)
			return is
		}
		if sum.unheard >= turnsInARow && 2*sum.unheard > sum.fresh {
			is.Fault = fmt.Errorf("it fails %d of %d new chats%s (it %s)", sum.unheard, sum.fresh, where, is.Says)
			return is
		}
		if sum.served == 0 && sum.alike >= alikeCallers && sum.alikeInARow >= turnsInARow {
			is.Fault = fmt.Errorf("nobody gets an answer%s, and %d callers fare alike (it %s)", where, sum.alike, is.Says)
			return is
		}
	}
	return is
}

// turnWords is what became of the turns of a build, with its own doing first.
func turnWords(total map[outcome]int, strangers int) string {
	said := fmt.Sprintf("answered %d turns", total[turnServed])
	switch total[turnServed] {
	case 0:
		if len(total) == 0 {
			said = "was asked for nothing"
		}
	case 1:
		said = "answered 1 turn"
	}
	list := func(words map[outcome]string, order ...outcome) (parts []string) {
		for _, what := range order {
			if total[what] > 0 {
				parts = append(parts, fmt.Sprintf(words[what], total[what]))
			}
		}
		return parts
	}
	own := list(map[outcome]string{turnRefused: "refused %d itself", turnBarred: "turned %d away at the door", turnUnplaced: "knew no account for %d",
		turnLate: fmt.Sprintf("kept %%d waiting itself for %.0f seconds", LateAfter.Seconds()), turnBroken: "broke %d off"},
		turnRefused, turnBarred, turnUnplaced, turnLate, turnBroken)
	switch {
	case len(own) > 0:
		said += ", " + strings.Join(own, ", ")
	case len(total) > 0:
		said += " and failed none itself"
	}
	was := map[bool]string{true: "was", false: "were"}[total[turnWrong] == 1]
	others := list(map[outcome]string{turnWrong: "%d " + was + " refused as a wrong request", turnElsewhere: "%d got no answer or no room from a provider or a box",
		turnSentOn: "%d went on to another box"}, turnWrong, turnElsewhere, turnSentOn)
	if strangers > 0 {
		others = append(others, fmt.Sprintf("%d came from strangers", strangers))
	}
	if len(others) > 0 {
		said += "; besides, " + strings.Join(others, ", ")
	}
	return said
}

// LostSince says which accounts a build has lost, or whose login works no more with it. A build from before this says how many it has,
// and nothing of its logins.
func LostSince(before, now SettingsReport) error {
	if before.Accounts != nil && now.Accounts != nil && *now.Accounts < *before.Accounts {
		return fmt.Errorf("it has %d accounts, and the one before had %d", *now.Accounts, *before.Accounts)
	}
	if now.Logins == nil {
		return nil
	}
	lost := slices.DeleteFunc(slices.Clone(before.Logins), func(login string) bool { return slices.Contains(now.Logins, login) })
	if len(lost) == 0 {
		return nil
	}
	return errors.New("it has no working login any more for " + strings.Join(lost, ", "))
}

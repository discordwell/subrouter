//go:build edge

package edge

import (
	"cmp"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// World is both providers, with their own books. The program learns of an account only by what they answer.
type World struct {
	judges   int // how many turns were held against the promises
	mu       sync.Mutex
	accounts []*Account
	calls    []Call
	tape     *Tape
	judge    *Judge
	versions func() string // which version each machine runs, for a break in a world of two
	// fault says how the try-th sending of a turn fails, if it does.
	fault func(turn string, try int) Answer
	burn  float64 // percent of a week that a turn costs
	plans bool    // a turn costs that of the week of the usual plan, so a small plan more of its own. And answers on a socket come slowly too
	table bool    // a story has the providers answer as a table says, whatever their books hold. Its tape is the judge of who can serve
	five  float64 // how much of a week five hours can take, 0.22 as measured for Claude
	down  bool    // every connection is closed at once
	// slowRenewal is how long the provider takes to answer a renewal that it has already carried out.
	slowRenewal time.Duration
	// busyRenewals is the status with which the providers put off every renewal, 0 for none.
	busyRenewals int
	// lostClaims is how many answers to a claim get lost after the claim was carried out.
	lostClaims int
	lostBy     []string // the accounts whose claim that was
	// refusedClaims is how many claims the provider refuses without using a reset.
	refusedClaims int
	uses          func(from, to int32) bool // whether the daemon of a machine was told of another one
	byHand        bool                      // resets are used by somebody himself, who may do as he likes
	// claiming, when set, hears of each reading of an account and of each claim that has just been carried out or refused, and says
	// how long the provider's answer takes.
	claiming func(what string) time.Duration
	// slowPages, when set, says how long the pages about an account's limits and credits take now.
	slowPages func(a *Account, now time.Time) time.Duration
	// judgesChoice, when set, says why a chat should not have gone to an account that it was not on before. w.mu is held.
	judgesChoice func(c *Chat, got *Account, able []string, at time.Time) (promise, what string)
	startedAt    func(machine int32) time.Time // when the program of a machine started last
	// single is whether one program of the newest version has run on a machine alone since then. w.mu is held.
	single func(machine int32, since time.Time) bool
	// lost is whether an answer to a machine may have got lost since then, because its way to the providers was cut. w.mu is held.
	lost func(machine int32, since time.Time) bool
	// comesNow is whether a connection to a machine went on just now that had stood still since then. What was on it comes, and
	// nobody can call it back. w.mu is held.
	comesNow func(machine int32, since, now time.Time) bool
	hub      http.HandlerFunc         // GitHub, for a story of releases
	keys     keyBook                  // what its turns by key are answered
	pictures atomic.Int64             // that its chats have seen
	bodies   []sentTurn               // what agents sent, as they sent it
	heads    []head                   // how turns came to the providers
	unbidden []unbidden               // what the daemons sent by themselves
	unserved []string                 // the models that Anthropic does not serve, though a table has them: a 400
	held     int                      // turns through a box that were held against the same without one
	turns    map[string]int           // of each chat
	blamed   map[string]int           // the status with which a provider blamed the agent itself for a turn
	left     map[string]time.Time     // when the agent of a turn left
	lasted   map[string]time.Duration // how long the providers themselves took over a turn
	cut      map[string]bool          // the turns whose answer the provider itself broke off
}

// Account is one subscription, as its provider keeps it.
type Account struct {
	Name                 string
	Codex                bool
	Plan                 string
	Meters               string  // how OpenAI counts it: "", weekFirst, byMonth or byUse
	Spark                float64 // percent used of the limit that the model spark has for itself, 0 for an account without one
	Nova                 float64 // the same for a family of Claude that nobody has heard of, whose limit the provider names itself
	Week, Five, Fable    float64 // percent used
	Credits              float64 // what it goes on with once its plan is spent, in percents of a week: a turn then costs of these. At Claude that is extra usage, which costs money
	mayPay               bool    // somebody has said that extra usage may be spent
	Unlimited            bool    // it goes on for as long as it likes
	WeekRolls, FiveRolls time.Time
	FableRolls           time.Time     // when that is not with the week
	LoginFor             time.Duration // how long its access tokens last, 0 for as long as usual
	SignInFor            time.Duration // how long a sign-in in the browser lasts, four weeks if not given
	Resets               []*Reset
	Next                 []Answer      // each replaces the answer to one turn
	Waits                bool          // its week begins with the first turn after the last one rolled, as Codex's do
	waiting              bool          // for that turn
	Lacks                string        // a model that its plan has not
	NextClaims           []ClaimAnswer // each replaces the answer to one request for a reset
	Dead                 bool          // its login ended for good
	WorkspaceFull        bool          // its workspace has spent its money, so turns are refused while its own limits read well
	hasMoney             time.Time     // since when that is over, of which nobody tells the daemon
	Barred               bool          // its provider lets nobody in with a login of it, and renews each all the same: a 403
	BarredTurns          bool          // the same for turns alone: its usage page answers
	FailedLists          int           // how many of the next questions for the list of its credits fail
	Takes                int           // turns at once, 0 for any number
	Pauses               time.Time     // until then it puts off every turn, and says for how long
	most                 int           // how many of its turns have run at once
	Own                  bool          // its login came from its owner's own Codex or went there, so the pool does not serve it
	InUse                bool          // and his Codex uses it now
	Setup                string        // a token that is good for a year, renews nothing and may not look up its limits
	OnHold               bool          // the provider renews no login of it, and serves what it has
	Keeps                float64       // percent of its week that its owner keeps back
	PinnedOnly           bool          // its owner keeps it for sessions that name it
	Last                 bool          // its owner wants new chats there only once no other has room (goesLast)
	SlowUsage            time.Duration // between looking up its limits or its credits and answering
	ShyAfterClaim        bool          // from its next claim on, NoUsage
	MuteAfterClaim       time.Duration // for so long its usage page names no resets
	Seldom               int           // its usage page answers one question in so many
	Refused              []span        // when its usage page answers none
	SaysWhen             bool          // and says so, with a Retry-After. early is how often it was asked before that all the same
	SaysFor              time.Duration // which names this, and not the time until it answers
	early                int
	NoUsage              bool // its usage is refused with a 429
	running              int
	machine              int32
	places               []int32 // the machines that a login of it may lie on, since somebody put it there or named them
	access, refresh      string
	spent                map[string]bool // refresh tokens that were presented
	revoked              map[string]bool // access tokens that the provider ended early
	expires              time.Time
	generation           int
	issued               *int       // logins and renewals of all its logins together: no two tokens are alike
	ends                 time.Time  // when its login ends, however often it is renewed: Claude Code writes that down
	older                []*Account // the logins that it had before each new sign-in, which go on working
	told                 bool       // somebody was told that its login ended
	shutOut              bool       // it refused a turn since its organization is barred: nobody asks it again until he signs in or pins a turn to it
	rolled               time.Time  // when a limit that it was at rolled
	reads                []time.Time
	refused              time.Time    // when it last refused to
	wrong                [6]time.Time // when its week, its Fable, its five hours, its refusal, its resets and whether it takes chats last stood wrongly on the page
	asked                int          // how often its usage page was asked
	asking               []asking     // the requests for its pages that a daemon waits for
	claims               []Ask
	heard                []Told        // in order, for the last minutes
	fresh                time.Time     // since when it has its whole week, unless something was spent since
	turned               time.Time     // when a chat last asked for it
	empty                time.Time     // since when its week is used up
	Silent               string        // what its usage page says instead of its resets: "nothing", or "unavailable". Or "the week", whose figure it leaves out, "Fable's limit", which it does not name, "an error" or "a web page" instead of all
	Misjudged            bool          // Anthropic refuses a small question about it as if its week and its five hours were spent, and takes its turns
	Cools                time.Time     // until then Anthropic lets nobody use a reset of it, and says so
	Behind               time.Duration // for so long after a claim its usage page shows what it showed before
	before               *Account
	speaks               time.Time // when its usage page names resets again, after MuteAfterClaim
	catchesUp            time.Time // until then nobody can know what a claim gave back
	unheard              any       // the answer to its last claim, until somebody hears of it
}

// Told is what a provider said last of an account's limits, and when: in percent, as whole numbers.
type Told struct {
	at                   time.Time
	week, five, fable    int
	weekRolls, fiveRolls time.Time
	fableRolls           time.Time
	resets               []string // that it holds, by their ends. nil when it was a turn's answer, which says nothing of them
	resetsAt             time.Time
}

// tells writes down that the provider says now how its account stands.
func (a *Account) tells(now time.Time, resets bool) {
	from, said := a, Told{}
	if len(a.heard) > 0 {
		said = a.heard[len(a.heard)-1]
	}
	if resets && now.Before(a.catchesUp) {
		if a.before == nil {
			a.catchesUp = now
		} else {
			from = a.before
		}
	} else if resets {
		a.before = nil
	}
	whole := func(used float64) int { return min(100, int(used)) }
	if from.Silent == "the week" && resets {
		return // it says nothing new of the week
	}
	said.at, said.week, said.five, said.fable, said.weekRolls, said.fiveRolls, said.fableRolls = now, whole(from.Week), whole(from.Five), whole(from.Fable), from.WeekRolls, from.FiveRolls, from.fableRolls()
	if resets {
		said.resets, said.resetsAt = []string{}, now
		for _, r := range from.held(now) {
			said.resets = append(said.resets, slices.Repeat([]string{at(r.Ends)}, r.left())...)
		}
		slices.Sort(said.resets)
	}
	for len(a.heard) > 1 && now.Sub(a.heard[1].at) > 20*time.Minute {
		a.heard = a.heard[1:]
	}
	a.heard = append(a.heard, said)
}

// asking is one request for a page about an account's limits or its resets.
type asking struct {
	page  string
	began time.Time
	r     *http.Request
	over  *bool
}

// waitsFor writes down that a daemon asks for such a page, and holds that it does not wait for the same one already: a
// provider that is slow because it is in trouble is asked once. A new worker does not know what the last one asks for,
// and the older versions did not hold to it. w.mu is held, and is not when over is called.
func (w *World) waitsFor(a *Account, path string, r *http.Request, now time.Time) (over func()) {
	if w.single == nil || r.Method != "GET" || !strings.HasSuffix(path, "/usage") && !strings.HasSuffix(path, "/rate-limit-reset-credits") {
		return func() {}
	}
	a.asking = slices.DeleteFunc(a.asking, func(o asking) bool { return *o.over || o.r.Context().Err() != nil })
	for _, o := range a.asking {
		from, _, _ := net.SplitHostPort(r.RemoteAddr)
		other, _, _ := net.SplitHostPort(o.r.RemoteAddr)
		if o.page == path && from == other && w.single(a.machine, o.began) { // an account can lie on two machines
			w.judge.broke(nothingSpentUnasked, "the daemon asks for %s of %s at %s, and has waited for it since %s", path, a.Name, now.UTC().Format("15:04:05"), o.began.UTC().Format("15:04:05"))
		}
	}
	done := false
	a.asking = append(a.asking, asking{path, now, r, &done})
	return func() {
		w.mu.Lock()
		done = true
		w.mu.Unlock()
	}
}

// Ask is one request for a reset, as it reached the provider.
type Ask struct {
	at      time.Time
	request string // the same request again is the same claim
	what    string // what came of it
	atLimit bool   // the account was at its limit then, so its chats wait for the answer
}

// ClaimAnswer is the answer to a request for a reset when it is not the usual one.
type ClaimAnswer struct {
	Status int           // 429, 500: nothing is used, but with Lost
	After  time.Duration // how long a 429 says to wait
	Result string        // "cooldown", "not_limited" ...: nothing is used
	Lost   bool          // it is carried out, and nobody hears of it: the connection closes, or Status is the answer
	Slow   time.Duration // before the answer, and after it is carried out
}

// unheard is after how long the program no longer listens for the answer to a claim.
const unheard = 15 * time.Second

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// Reset is a saved usage-limit reset.
type Reset struct {
	ID      string
	asked   string   // the request that claimed it: the same request again is the same claim
	Clears  []string // the limits that it gives back, when that is not the week or Fable
	Type    string   // of a credit, when it is another than the usual one
	Paused  bool
	Endless bool // the provider names no end
	Count   int  // how often it can be used, once if nothing is said
	Fable   bool
	// NeedsLimit: it cannot be used below a limit. Every reset said so in November 2026. On
	// 2026-12-22 none did, for all 19 accounts that held one, whatever was used of their week.
	NeedsLimit bool
	Ends       time.Time
	Claimed    []time.Time
	used       float64 // percent of the week or of Fable, when it ended or by now
}

// lasts writes down for each reset that has not ended by then what it would give back.
func (a *Account) lasts(by time.Time) {
	for _, r := range a.Resets {
		switch {
		case !by.Before(r.Ends):
		case r.Fable:
			r.used = a.Fable
		case a.Codex: // which begins a new week, and throws away what is left of this one
			r.used = 100*a.WeekRolls.Sub(r.Ends).Hours()/a.period().Hours() - (100 - a.Week)
		default:
			r.used = a.Week
		}
	}
}

// Answer is a turn's answer when it is not the usual one.
type Answer struct {
	Status int           // 529, 500 ...
	Wall   string        // "7d", "5h", "7d_oi": the usage limit that refuses
	Shed   bool          // a 429 that names no usage limit
	Wait   time.Duration // what such a 429 says to wait, if anything
	Drop   bool          // the connection closes with no answer
	Cut    bool          // the answer ends in the middle
	Inside string        // an error event inside a 200
	Late   bool          // the limit comes after the first words
	Drips  time.Duration // between two events
	Slow   time.Duration // before the first byte
	Hold   chan struct{} // the answer waits for this
	Type   string        // of the error, when that is another than the usual one of its Status
	Page   bool          // a web page stands where the error should be
	Blames bool          // the agent asked for something wrong, so it has to hear this itself
	Extra  string        // the limit past which extra usage pays for it
}

func (a Answer) usual() bool { return a == Answer{} }

// Call is one request that a provider got for a turn.
type Call struct {
	At                         time.Time
	Turn, Account, Model, Kind string   // Kind: begun, wall, shed, busy, fault, login, claim
	Full                       []string // the accounts without room for that model then, when it begun
	Credits                    bool     // it was paid out of the account's credits
}

const (
	opus   = "claude-opus-5-6"
	fable  = "claude-fable-5-2"
	haiku  = "claude-haiku-5"
	sonnet = "claude-sonnet-5"
	gpt    = "gpt-5.6-codex"
	spark  = "gpt-5.3-codex-spark"

	weekFirst = "week first" // it has no five hours, and its week stands where they do elsewhere
	byMonth   = "by month"   // its long limit is one of thirty days
	byUse     = "by use"     // a seat without a plan: Week is how much of its money for the month is spent

	day  = 24 * time.Hour
	week = 7 * day
	five = 5 * time.Hour
)

// period is how long its long limit runs, which is called its week everywhere here.
func (a *Account) period() time.Duration {
	if a.Meters == byMonth || a.Meters == byUse {
		return 30 * day
	}
	return week
}

// fableRolls is when its Fable comes back by itself.
func (a *Account) fableRolls() time.Time {
	if a.FableRolls.IsZero() {
		return a.WeekRolls
	}
	return a.FableRolls
}

// The names that lead to the providers.
var providers = []string{"api.anthropic.com", "platform.claude.com", "console.anthropic.com", "chatgpt.com", "auth.openai.com", "api.openai.com"}

func newWorld() *World {
	return &World{versions: func() string { return "" }, uses: func(int32, int32) bool { return true }, lost: func(int32, time.Time) bool { return false }, comesNow: func(int32, time.Time, time.Time) bool { return false }, five: 0.22, judge: &Judge{}, tape: &Tape{}, cut: map[string]bool{}, turns: map[string]int{}, blamed: map[string]int{}, left: map[string]time.Time{}, lasted: map[string]time.Duration{}}
}

func (w *World) add(accounts ...*Account) {
	now := time.Now()
	for _, a := range accounts {
		if a.WeekRolls.IsZero() {
			a.WeekRolls = now.Add(80*time.Hour + 30*time.Minute)
		}
		if a.FiveRolls.IsZero() {
			a.FiveRolls = now.Add(3 * time.Hour)
		}
		if a.Codex && a.Plan == "" {
			a.Plan = "plus"
		}
		if a.lasts(now); a.Week < 1 {
			a.fresh = now
		}
		a.spent, a.revoked = map[string]bool{}, map[string]bool{}
		a.issue(now)
		w.accounts = append(w.accounts, a)
	}
}

func (w *World) account(name string) *Account {
	for _, a := range w.accounts {
		if a.Name == name {
			return a
		}
	}
	return nil
}

func (w *World) set(name string, change func(*Account)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	a := w.account(name)
	if a == nil {
		panic(fmt.Sprintf("there is no account %q. So far:\n%s", name, w.tape))
	}
	change(a)
}

func (a *Account) issue(now time.Time) {
	if a.issued == nil {
		a.issued = new(int)
	}
	a.generation++
	*a.issued++
	a.refresh = fmt.Sprintf("refresh-%s-%d", a.Name, *a.issued)
	a.expires = now.Add(8 * time.Hour)
	a.access = fmt.Sprintf("tok-%s-%d", a.Name, *a.issued)
	if a.Codex {
		a.expires = now.Add(48 * time.Hour)
	}
	if a.LoginFor > 0 {
		a.expires = now.Add(a.LoginFor)
	}
	if a.Codex {
		a.access = a.jwt(now)
	}
	if a.Setup != "" {
		a.access, a.refresh, a.expires = a.Setup, "a setup token renews nothing", now.Add(365*day)
	}
}

// signIn is a new login in the browser. The one from before goes on by itself.
func (a *Account) signIn(now time.Time) {
	before := *a
	before.older, before.Name = nil, a.Name+", its older login"
	a.older, a.Dead, a.told, a.shutOut, a.spent = append(a.older, &before), false, false, false, map[string]bool{}
	a.ends = now.Add(cmp.Or(a.SignInFor, 4*week))
	a.issue(now)
}

// revoke ends the access token, and the provider still renews it.
func (a *Account) revoke() { a.revoked[a.access] = true }

// owner is whose account it is, and the same for all its logins.
func (a *Account) owner() string {
	name, _, _ := strings.Cut(a.Name, ",")
	return name
}

func (a *Account) organization() string { return "org-" + a.owner() + "-0001" }

func (a *Account) jwt(now time.Time) string {
	e := func(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
	return e(map[string]string{"alg": "none", "typ": "JWT"}) + "." + e(map[string]any{"exp": a.expires.Unix(), "iat": now.Add(-time.Minute).Unix(), "jti": fmt.Sprintf("%s-%d", a.Name, a.generation),
		"https://api.openai.com/auth":    map[string]any{"chatgpt_user_id": "user-" + a.owner(), "chatgpt_account_id": "ws-" + a.owner(), "chatgpt_plan_type": a.Plan},
		"https://api.openai.com/profile": map[string]any{"email": a.owner() + "@example.com"}}) + ".sig"
}

func (a *Account) roll(now time.Time) {
	if a.empty.IsZero() && a.Week >= 100 {
		a.empty = now
	}
	for !now.Before(a.WeekRolls) {
		a.rolled, a.fresh, a.empty = a.WeekRolls, a.WeekRolls, time.Time{}
		if a.FableRolls.IsZero() {
			a.Fable = 0
		}
		a.Week, a.WeekRolls, a.waiting = 0, a.WeekRolls.Add(a.period()), a.Waits
		a.lasts(a.rolled)
	}
	if a.waiting {
		a.WeekRolls = now.Add(a.period())
	}
	for !a.FableRolls.IsZero() && !now.Before(a.FableRolls) {
		if a.Fable > 90 {
			a.rolled = a.FableRolls
		}
		a.Fable, a.FableRolls = 0, a.FableRolls.Add(week)
		a.lasts(a.FableRolls.Add(-week))
	}
	if a.Meters == weekFirst || a.Meters == byUse {
		a.Five = 0 // OpenAI counts no five hours for such a one
	}
	if !now.Before(a.FiveRolls) {
		if a.Five > 90 {
			a.rolled = a.FiveRolls
		}
		a.Five, a.FiveRolls = 0, now.Add(five)
	}
}

// can is whether the account answers this model now. A meter's last percent is nobody's to promise.
// full reports whether a limit refuses the model now. It starts no new window, as asking the provider would.
func (a *Account) full(model string, now time.Time) bool {
	return a.pastPlan(model, now) && !(a.goesOn(model) && (a.Codex || a.mayPay))
}

// goesOn is whether credits pay for a turn once the plan is spent, as OpenAI is assumed to do it (accounts.CreditsInfo.Left).
func (a *Account) goesOn(model string) bool {
	return (a.Unlimited || a.Credits > 0) && !a.WorkspaceFull && !(model == spark && a.Spark > 0)
}

// pastPlan is full by the plan alone.
func (a *Account) pastPlan(model string, now time.Time) bool {
	if a.WorkspaceFull {
		return true
	}
	if model == spark && a.Spark > 0 {
		return a.Spark >= 99
	}
	if now.Before(a.FiveRolls) && a.Five >= 99 {
		return true
	}
	return !strings.Contains(model, "haiku") && (now.Before(a.WeekRolls) && a.Week >= 99 || strings.Contains(model, "nova") && a.Nova >= 99 || strings.Contains(model, "fable") && now.Before(a.fableRolls()) && a.Fable >= 99)
}

func (a *Account) can(model string, now time.Time) bool {
	a.roll(now)
	if now.Before(a.catchesUp) {
		return false
	}
	if a.Lacks == model || now.Before(a.Pauses) || a.Own || a.Dead || a.Barred || a.BarredTurns || a.shutOut || a.revoked[a.access] || a.OnHold && !now.Add(2*time.Minute).Before(a.expires) || a.full(model, now) {
		return false
	}
	if strings.Contains(model, "haiku") {
		return true // the week's limit is not Haiku's: measured live on 2026-11-30, PATCHES §130
	}
	if a.PinnedOnly || a.Keeps > 0 && a.Week >= 99-a.Keeps && a.WeekRolls.Sub(now) > day {
		return false // for whoever does not name it
	}
	return true
}

// wall is the limit that refuses a model.
func (a *Account) wall(model string) string {
	if a.goesOn(model) {
		return ""
	}
	switch {
	case a.WorkspaceFull:
		return "workspace"
	case model == spark && a.Spark > 0:
		if a.Spark >= 100 {
			return "7d"
		}
	case a.Five >= 100:
		return "5h"
	case a.Week >= 100 && !strings.Contains(model, "haiku"):
		return "7d"
	case a.Fable >= 100 && strings.Contains(model, "fable"):
		return "7d_oi"
	case a.Nova >= 100 && strings.Contains(model, "nova"):
		return "7d_nova"
	}
	return ""
}

var turnID = regexp.MustCompile(`turn-[A-Za-z0-9._-]*-[0-9]+`)

func (w *World) who(r *http.Request) *Account {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	for _, a := range w.accounts {
		if a.access == token || a.revoked[token] {
			return a
		}
		for _, before := range a.older {
			if before.access == token {
				return before
			}
		}
	}
	return nil
}

// lets is whether a request's login is good.
func (a *Account) lets(r *http.Request, now time.Time) bool {
	if a != nil && a.Codex && strings.HasPrefix(r.URL.Path, "/backend-api/wham/") && r.Header.Get("Chatgpt-Account-Id") != "ws-"+a.owner() {
		return false // the login is good, and the request names no workspace of its owner
	}
	return a != nil && !a.Dead && !a.Barred && !(a.BarredTurns && strings.Contains(r.URL.Path, "/messages")) && now.Before(a.expires) && !a.revoked[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
}

func (w *World) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	if websocket.IsWebSocketUpgrade(r) {
		w.socket(rw, r)
		return
	}
	body, cut := io.ReadAll(r.Body)
	came := headOf(r)
	w.mu.Lock()
	if w.down {
		w.mu.Unlock()
		drop(rw)
		return
	}
	now := time.Now()
	reply := func(status int, v any) {
		w.mu.Unlock()
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(status)
		_ = json.NewEncoder(rw).Encode(v)
	}
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	path := host + r.URL.Path
	if host == github && w.hub != nil {
		w.mu.Unlock()
		w.hub(rw, r)
		return
	}
	w.byItself(r, path, came, body)
	if path == "platform.claude.com/v1/oauth/token" || path == "auth.openai.com/oauth/token" {
		if w.busyRenewals != 0 {
			w.tape.line("  provider is too busy to renew a login: %d", w.busyRenewals)
			reply(w.busyRenewals, map[string]any{"error": map[string]string{"type": "overloaded_error", "message": "Overloaded"}})
			return
		}
		status, v := w.token(path, body, now)
		if slow := w.slowRenewal; slow > 0 {
			w.mu.Unlock()
			time.Sleep(slow)
			w.mu.Lock()
		}
		reply(status, v)
		return
	}
	if w.byKey(rw, r, path, body) {
		return
	}
	w.leaks(path, r.Header)
	a := w.who(r)
	id := turnID.FindString(string(body))
	if a != nil && a.Dead {
		a.told = true
	}
	if a != nil && a.shutOut && id == "" && strings.Contains(path, "/messages") {
		w.judge.broke(nothingSpentUnasked, "the daemon itself asks %s, whose organization is barred, for an answer", a.Name)
	}
	if !a.lets(r, now) {
		name := "a login that nobody has"
		if a != nil {
			name = a.Name
		}
		if id != "" {
			w.calls = append(w.calls, Call{At: now, Turn: id, Account: name, Kind: "login"})
			w.tape.line("  provider refuses the login of a turn")
		}
		if a != nil && (a.Barred || a.BarredTurns) && !a.Codex {
			a.shutOut = a.shutOut || strings.Contains(path, "/messages")
			reply(403, map[string]any{"type": "error", "error": map[string]string{"type": "permission_error", "message": "OAuth authentication is currently not allowed for this organization."}})
			return
		}
		if strings.HasPrefix(path, "chatgpt.com") {
			reply(401, map[string]any{"error": map[string]string{"code": "token_expired", "message": "Provided authentication token is expired. Please try signing in again."}})
			return
		}
		reply(401, map[string]any{"type": "error", "error": map[string]string{"type": "authentication_error", "message": "invalid bearer token"}})
		return
	}
	if strings.Contains(path, "/messages") {
		a.shutOut = false
	}
	if strings.Contains(string(body), `"signature":"gemini:`) {
		reply(400, map[string]any{"type": "error", "error": map[string]string{"type": "invalid_request_error", "message": "messages.1.content.0: Invalid `signature` in `thinking` block"}})
		return
	}
	defer w.waitsFor(a, path, r, now)()
	a.roll(now)
	if usage := path == "api.anthropic.com/api/oauth/usage" || path == "chatgpt.com/backend-api/wham/usage"; usage && a.refusesUsage(now) {
		for _, s := range a.Refused {
			if a.SaysWhen && now.Before(s.to) && !now.Before(s.from) {
				rw.Header().Set("Retry-After", fmt.Sprint(int(cmp.Or(a.SaysFor, s.to.Sub(now)).Seconds())+1))
			}
		}
		reply(429, map[string]any{"error": map[string]string{"type": "rate_limit_error", "message": "Too many usage requests"}})
		return
	}
	switch usage := strings.HasSuffix(path, "/usage"); {
	case usage && a.Silent == "an error":
		reply(500, map[string]any{"error": map[string]string{"type": "api_error", "message": "Internal server error"}})
	case usage && a.Silent == "a web page":
		rw.Header().Set("Content-Type", "text/html")
		w.mu.Unlock()
		_, _ = rw.Write([]byte("<html><title>Just a moment...</title></html>"))
	case path == "api.anthropic.com/api/oauth/usage" && a.Setup != "":
		reply(403, map[string]any{"type": "error", "error": map[string]string{"type": "permission_error", "message": "OAuth token does not meet scope requirement user:profile"}})
	case path == "api.anthropic.com/api/oauth/usage":
		a.reads = append(a.reads, now)
		w.tape.read("usage", a.Name)
		seen := a.claudeUsage(now)
		a.tells(now, true)
		w.lingers("a reading", a)
		reply(200, seen)
	case path == "api.anthropic.com/api/oauth/profile":
		w.tape.read("profile", a.Name)
		reply(200, map[string]any{"account": map[string]string{"uuid": "acct-" + a.owner() + "-0001", "email_address": a.owner() + "@example.com"}, "organization": map[string]string{"uuid": a.organization()}})
	case r.Method == "POST" && strings.HasSuffix(path, "/reset_rate_limits"), path == "chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume":
		if w.refusedClaims > 0 {
			w.refusedClaims--
			w.lingers("a claim", a)
			reply(200, map[string]any{"result": "cooldown", "resets_left": 1})
			return
		}
		answer := ClaimAnswer{}
		if len(a.NextClaims) > 0 {
			answer, a.NextClaims = a.NextClaims[0], a.NextClaims[1:]
		}
		said := any(map[string]any{"result": answer.Result, "resets_left": len(a.held(now))})
		if !answer.Lost && (answer.Status > 0 || answer.Result != "") {
			a.asks(body, now, cmp.Or(answer.Result, fmt.Sprint(answer.Status)))
		} else {
			said = w.claim(a, body, now)
			a.unheard = said
		}
		w.lingers("a claim", a)
		if a.before == nil && (answer.Lost || answer.Slow >= unheard) { // until somebody reads the usage page
			a.catchesUp = later(a.catchesUp, now.Add(day))
		}
		if answer.Slow == 0 {
			answer.Slow = time.Second // or what was read for the claim would be as new as its answer
		}
		a.catchesUp = later(a.catchesUp, now.Add(answer.Slow))
		w.mu.Unlock()
		time.Sleep(answer.Slow)
		w.mu.Lock()
		if answer.Status > 0 {
			if answer.After > 0 {
				rw.Header().Set("Retry-After", fmt.Sprint(int(answer.After.Seconds())))
			}
			reply(answer.Status, map[string]any{"type": "error", "error": map[string]string{"type": "api_error", "message": "try again later"}})
			return
		}
		if answer.Lost {
			w.mu.Unlock()
			drop(rw)
			return
		}
		if w.lostClaims > 0 {
			w.lostClaims--
			w.lostBy = append(w.lostBy, a.Name)
			w.mu.Unlock()
			drop(rw)
			return
		}
		a.gaveBack(said)
		a.unheard = nil
		reply(200, said)
	case path == "chatgpt.com/backend-api/wham/usage":
		a.reads = append(a.reads, now)
		w.tape.read("usage", a.Name)
		seen := a.codexUsage(now)
		a.tells(now, true)
		w.lingers("a reading", a)
		reply(200, seen)
	case path == "chatgpt.com/backend-api/wham/rate-limit-reset-credits" && a.FailedLists > 0:
		a.FailedLists--
		reply(500, map[string]any{"error": map[string]string{"message": "Internal server error"}})
	case path == "chatgpt.com/backend-api/wham/rate-limit-reset-credits":
		seen := a.credits(now)
		if a.unheard != nil { // the list says that this claim landed
			a.gaveBack(a.unheard)
			a.unheard = nil
		}
		w.lingers("a list", a)
		reply(200, map[string]any{"credits": seen})
	case path == "api.anthropic.com/api/claude_code/policy_limits":
		w.tape.call("policy_limits", a.Name, r, nil)
		reply(200, map[string]any{"restrictions": map[string]any{}})
	case path == "api.anthropic.com/api/hello":
		w.tape.call("hello", a.Name, r, nil)
		reply(200, map[string]any{})
	case path == "api.anthropic.com/v1/messages/count_tokens":
		w.tape.call("count_tokens", a.Name, r, body)
		reply(200, map[string]int{"input_tokens": 10})
	case path == "chatgpt.com/backend-api/codex/models" || path == "api.anthropic.com/v1/models":
		w.tape.call("models", a.Name, r, nil)
		reply(200, map[string]any{"data": []any{}, "models": []any{map[string]string{"slug": gpt}}})
	case path == "api.anthropic.com/v1/messages" || strings.HasPrefix(path, "chatgpt.com/backend-api/codex/responses"): // and /compact
		if cut == nil {
			w.asSent(a, id, r, came, body)
		}
		w.turn(rw, r, a, id, body, now) // unlocks
	default:
		w.tape.call(path, a.Name, r, nil)
		reply(404, map[string]string{"error": "not found"})
	}
}

// Headers and names that are the program's own business.
var internal = regexp.MustCompile(`(?i)subrouter|^x-pool|^x-peer|^x-model$|^x-user-email$`)

func (w *World) leaks(path string, h http.Header) {
	for k, v := range h {
		if internal.MatchString(k) || internal.MatchString(strings.Join(v, " ")) {
			w.judge.broke(nothingInternalLeaks, "%s got the header %s", path, k)
		}
	}
}

func drop(rw http.ResponseWriter) {
	if h, ok := rw.(http.Hijacker); ok {
		if c, _, err := h.Hijack(); err == nil {
			c.Close()
			return
		}
	}
	panic(http.ErrAbortHandler)
}

func (w *World) token(path string, body []byte, now time.Time) (int, any) {
	all := slices.Clone(w.accounts)
	for _, a := range w.accounts {
		all = append(all, a.older...)
	}
	for _, a := range all {
		if strings.Contains(string(body), a.refresh) && !regexp.MustCompile(regexp.QuoteMeta(a.refresh)+`[0-9]`).Match(body) {
			if a.OnHold {
				a.told = true
				w.tape.line("  provider has %s on hold and does not renew it", a.Name)
				return 403, map[string]any{"error": map[string]string{"type": "account_on_hold", "message": "account_on_hold: this account is restricted"}}
			}
			if a.Dead {
				a.told = true
				w.tape.line("  provider refuses to renew %s", a.Name)
				return a.noGrant("refresh_token_invalidated")
			}
			if a.InUse {
				w.judge.broke(ownLoginUntouched, "the pool renewed the login of %s, which its owner uses himself", a.Name)
			}
			a.spent[a.refresh] = true
			a.issue(now)
			w.tape.line("  provider renews %s", a.Name)
			return 200, map[string]any{"access_token": a.access, "refresh_token": a.refresh, "id_token": a.access, "expires_in": int(a.expires.Sub(now).Seconds()), "token_type": "Bearer"}
		}
		for old := range a.spent {
			if strings.Contains(string(body), old+`"`) || strings.HasSuffix(string(body), old) || strings.Contains(string(body), old+"&") {
				if a.InUse {
					w.judge.broke(ownLoginUntouched, "the pool presented a spent token of %s, whose login its owner uses himself", a.Name)
				} else {
					w.judge.broke(refreshTokenOnce, "%s was presented again", old)
				}
				if !a.Dead {
					w.tape.line("  provider gets a refresh token of %s for the second time, and ends its login", a.Name)
				}
				a.Dead = true
				return a.noGrant("refresh_token_reused")
			}
		}
	}
	return 400, map[string]string{"error": "invalid_grant"}
}

// noGrant is how each provider refuses to renew a login. OpenAI's codes are those that its own Codex reads.
func (a *Account) noGrant(code string) (int, any) {
	if a.Codex {
		return 401, map[string]any{"error": map[string]string{"code": code, "type": "invalid_request_error", "message": "Your refresh token cannot be used. Please try signing in again."}}
	}
	return 400, map[string]string{"error": "invalid_grant", "error_description": "Refresh token not found or invalid"}
}

func at(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func (a *Account) held(now time.Time) []*Reset {
	return slices.DeleteFunc(a.listed(now), func(r *Reset) bool { return !now.Before(r.Ends) })
}

// listed are the resets that the provider's lists name: those that are left, and for a day those that ran out.
func (a *Account) listed(now time.Time) (left []*Reset) {
	for _, r := range a.Resets {
		if r.left() > 0 && now.Before(r.Ends.Add(day)) {
			left = append(left, r)
		}
	}
	return left
}

func (a *Account) refusesUsage(now time.Time) bool {
	a.asked++
	no := a.NoUsage || a.Seldom > 0 && a.asked%a.Seldom > 0 || slices.ContainsFunc(a.Refused, func(s span) bool { return !now.Before(s.from) && now.Before(s.to) })
	if no {
		if a.SaysWhen && slices.ContainsFunc(a.Refused, func(s span) bool { return !a.refused.Before(s.from) && now.Before(s.to) }) {
			a.early++
		}
		a.refused = now
	}
	return no
}

type span struct{ from, to time.Time }

func (a *Account) claudeUsage(now time.Time) any {
	if a.before != nil && now.Before(a.catchesUp) {
		return a.before.claudeUsage(now)
	}
	grants := []any{}
	for _, g := range a.listed(now) {
		grants = append(grants, map[string]any{"id": g.ID, "resets_total": max(1, g.Count), "resets_left": g.left(), "paused": g.Paused, "usable_now": g.usable(a), "use_requires_limit": g.NeedsLimit, "ends_at": g.end(), "clears": g.clears()})
	}
	exhausted := []string{}
	if a.Week >= 100 {
		exhausted = append(exhausted, "seven_day")
	}
	if a.Fable >= 100 {
		exhausted = append(exhausted, "seven_day_overage_included")
	}
	block := map[string]any{"eligible": true, "at_limit": len(exhausted) > 0, "exhausted": exhausted, "grants": grants}
	if now.Before(a.Cools) {
		block["cooldown_until"] = at(a.Cools)
	}
	if next := a.held(now); len(next) > 0 {
		block["next_grant_id"] = next[0].ID
	}
	meter := func(used float64, rolls time.Time) any {
		return map[string]any{"utilization": min(100, int(used)), "resets_at": at(rolls)}
	}
	switch {
	case a.Silent == "nothing" || now.Before(a.speaks):
		block = nil
	case a.Silent == "unavailable":
		block = map[string]any{"eligible": false, "ineligible_reason": "unavailable", "grants": []any{}}
	}
	whole := meter(a.Week, a.WeekRolls)
	if a.Silent == "the week" {
		whole.(map[string]any)["utilization"] = nil
	}
	fables := meter(a.Fable, a.fableRolls())
	if a.Silent == "Fable's limit" {
		fables = nil
	}
	limits := []any{}
	if a.Nova > 0 {
		limits = append(limits, map[string]any{"kind": "weekly_scoped", "percent": min(100, int(a.Nova)), "resets_at": at(a.WeekRolls), "scope": map[string]any{"model": map[string]any{"display_name": "Nova"}}})
	}
	extra := map[string]any{"is_enabled": false, "monthly_limit": 5000, "used_credits": 120.5, "utilization": nil, "disabled_reason": "out_of_credits"}
	if a.Credits > 0 {
		extra = map[string]any{"is_enabled": true, "monthly_limit": 5000, "used_credits": 5000 - 10*a.Credits, "utilization": 100 - a.Credits/5}
	}
	return map[string]any{"limits": limits, "five_hour": meter(a.Five, a.FiveRolls), "seven_day": whole, "seven_day_oauth_apps": fables, "cedar_ember": block,
		"extra_usage": extra}
}

func (r *Reset) left() int { return max(1, r.Count) - len(r.Claimed) }

// usable is what Anthropic's page says of it, and what a claim is answered by.
func (r *Reset) usable(a *Account) bool { return !r.Paused && !r.belowLimit(a) }

func (r *Reset) belowLimit(a *Account) bool { return r.NeedsLimit && a.Week < 100 && a.Fable < 100 }

// gaveBack writes down what the answer to a claim says of the account.
func (a *Account) gaveBack(answer any) {
	cleared, _ := answer.(map[string]any)["cleared"].([]string)
	if len(a.heard) == 0 || cleared == nil {
		return
	}
	said := a.heard[len(a.heard)-1]
	said.at = time.Now()
	for _, meter := range cleared {
		switch meter {
		case "five_hour":
			said.five = 0
		case "seven_day":
			said.week, said.weekRolls, said.fableRolls = 0, a.WeekRolls, a.fableRolls()
		case "seven_day_overage_included":
			said.fable = 0
		}
	}
	a.heard = append(a.heard, said)
}

// end is what the provider says of it.
func (r *Reset) end() any {
	if r.Endless {
		return nil
	}
	return at(r.Ends)
}

func (r *Reset) clears() []string {
	switch {
	case r.Clears != nil:
		return r.Clears
	case r.Fable:
		return []string{"seven_day_overage_included"}
	}
	return []string{"seven_day", "seven_day_overage_included"}
}

func (a *Account) codexUsage(now time.Time) any {
	if a.before != nil && now.Before(a.catchesUp) {
		return a.before.codexUsage(now)
	}
	window := func(used float64, size time.Duration, rolls time.Time) any {
		return map[string]any{"used_percent": min(100, int(used)), "limit_window_seconds": int(size.Seconds()), "reset_after_seconds": int(rolls.Sub(now).Seconds()), "reset_at": rolls.Unix()}
	}
	full, whole := a.Week >= 100 || a.Five >= 100, window(a.Week, a.period(), a.WeekRolls)
	if a.Silent == "the week" {
		delete(whole.(map[string]any), "used_percent")
	}
	page := map[string]any{"plan_type": a.Plan, "credits": map[string]any{"has_credits": a.Unlimited || a.Credits > 0, "unlimited": a.Unlimited, "balance": fmt.Sprintf("%.2f", a.Credits)}, "rate_limit": map[string]any{"allowed": !full, "limit_reached": full, "primary_window": window(a.Five, five, a.FiveRolls), "secondary_window": whole},
		"rate_limit_reset_credits": map[string]any{"available_count": len(a.held(now))}}
	if a.Silent == "nothing" {
		delete(page, "rate_limit_reset_credits")
	}
	switch a.Meters {
	case weekFirst:
		page["rate_limit"] = map[string]any{"allowed": !full, "limit_reached": full, "primary_window": window(a.Week, week, a.WeekRolls), "secondary_window": nil}
	case byUse:
		page["plan_type"], page["rate_limit"] = "self_serve_business_usage_based", nil
		page["spend_control"] = map[string]any{"reached": full, "individual_limit": map[string]any{"limit": "25000", "used": fmt.Sprintf("%.1f", 250*a.Week), "used_percent": int(a.Week), "remaining_percent": 100 - int(a.Week),
			"reset_after_seconds": int(a.WeekRolls.Sub(now).Seconds()), "reset_at": a.WeekRolls.Unix()}}
	}
	if a.Spark > 0 {
		page["additional_rate_limits"] = []any{map[string]any{"metered_feature": "codex_bengalfox", "limit_name": "GPT-5.3-Codex-Spark", "rate_limit": map[string]any{"allowed": a.Spark < 100, "limit_reached": a.Spark >= 100, "primary_window": window(a.Spark, five, a.FiveRolls), "secondary_window": window(a.Spark, week, a.WeekRolls)}}}
	}
	return page
}

func (a *Account) credits(now time.Time) []any {
	out := []any{}
	for _, r := range a.Resets {
		status := "available"
		if r.left() <= 0 {
			status = "redeemed" // it stays on the list
		}
		if now.Before(r.Ends.Add(day)) {
			out = append(out, map[string]any{"id": r.ID, "reset_type": cmp.Or(r.Type, "codex_rate_limits"), "status": status, "expires_at": r.end()})
		}
	}
	return out
}

// asks writes down a request for a reset, and is its name.
func (a *Account) asks(body []byte, now time.Time, what string) string {
	var ask struct {
		RequestID string `json:"request_id"`
		RedeemID  string `json:"redeem_request_id"`
	}
	_ = json.Unmarshal(body, &ask)
	a.claims = append(a.claims, Ask{now, ask.RequestID + ask.RedeemID, what, a.Week >= 100 || a.Fable >= 100})
	return ask.RequestID + ask.RedeemID
}

func (w *World) claim(a *Account, body []byte, now time.Time) any {
	request := a.asks(body, now, "carried out")
	for _, r := range a.Resets {
		if r.asked == request && len(r.Claimed) > 0 {
			w.tape.line("  provider is asked again for the claim of %s of %s", r.ID, a.Name)
			return a.claimed(r, now)
		}
	}
	w.calls = append(w.calls, Call{At: now, Account: a.Name, Kind: "claim"})
	left := a.held(now)
	i := slices.IndexFunc(left, func(r *Reset) bool { return strings.Contains(string(body), `"`+r.ID+`"`) })
	if i < 0 && !w.byHand {
		w.judge.broke(resetOnceNeverLapses, "%s was asked for a reset that it does not have: %s", a.Name, body)
	}
	if i < 0 {
		return map[string]any{"result": "already_used", "resets_left": 0, "code": "nothing_to_reset"}
	}
	r, used := left[i], a.Week
	if r.belowLimit(a) {
		w.tape.line("  provider refuses the claim of %s of %s, which is not at a limit", r.ID, a.Name)
		a.claims[len(a.claims)-1].what = "not_limited"
		return map[string]any{"result": "not_limited", "reason": "not_limited"}
	}
	if why := w.squandered(a, r, now); why != "" && !w.byHand {
		w.judge.broke(resetOnceNeverLapses, "%s of %s is used at %s, %s", r.ID, a.Name, now.UTC().Format("Mon 15:04:05"), why)
	}
	a.fresh, a.empty = now, time.Time{}
	w.tape.line("  provider claims %s of %s, whose week was %d%% used", r.ID, a.Name, int(a.Week))
	if a.Behind > 0 {
		before := *a
		before.Resets = nil
		for _, r := range a.Resets {
			same := *r
			before.Resets = append(before.Resets, &same)
		}
		a.before, a.catchesUp = &before, now.Add(a.Behind)
	}
	r.Claimed, r.asked = append(r.Claimed, now), request
	if a.Week = 0; r.Fable {
		a.rolled = now                  // what it gave back of a week that was used up too shows only on the next reading
		a.Week = max(0, used-a.Fable/2) // what Fable took of it comes back too: 97 to 47 on 2026-11-24, PATCHES §103
	}
	a.Fable, a.NoUsage, a.speaks = 0, a.NoUsage || a.ShyAfterClaim, now.Add(a.MuteAfterClaim)
	if a.Codex {
		a.Five = 0
		a.WeekRolls = now.Add(a.period())
	}
	a.lasts(now) // the others have less to give back now
	return a.claimed(r, now)
}

func (a *Account) claimed(r *Reset, now time.Time) any {
	return map[string]any{"result": "reset", "cleared": r.clears(), "resets_left": len(a.held(now)), "weekly_resets_at": at(a.WeekRolls), "code": "reset", "credit": map[string]any{"id": r.ID, "status": "redeemed", "redeemed_at": at(now)}}
}

// lingers takes the time that claiming says, and over a page that of the page, with the world unlocked.
func (w *World) lingers(over string, a *Account) {
	hears, takes := w.claiming, a.SlowUsage
	if over == "a claim" {
		takes = 0
	} else if w.slowPages != nil {
		takes = max(takes, w.slowPages(a, time.Now()))
	}
	if hears == nil && takes == 0 {
		return
	}
	w.mu.Unlock()
	if hears != nil {
		takes += hears(over)
	}
	time.Sleep(takes)
	w.mu.Lock()
}

// allButFable is what Anthropic now and then names in the refusal of a small question about an account that has room.
const allButFable = "5h and 7d"

// next is what the provider makes of a turn: its answer, and the line in its books.
func (w *World) next(a *Account, id, model string, now time.Time) Answer {
	answer := Answer{}
	try := 0
	if gone, ok := w.left[id]; ok && now.Sub(gone) > 2*time.Second && !w.lost(a.machine, gone.Add(-2*time.Minute)) && !w.comesNow(a.machine, gone, now) {
		w.judge.broke(answerWhole, "%s was sent to %s %v after its agent had left, at %s", id, a.Name, now.Sub(gone).Round(time.Second), now.UTC().Format("15:04:05.000"))
	}
	for _, c := range w.calls {
		if id != "" && c.Turn == id {
			try++
			if from := w.account(c.Account); c.Kind == "begun" && !(from != nil && from.machine == a.machine && w.lost(a.machine, c.At)) {
				w.judge.broke(answerWhole, "%s was sent to %s after its answer had begun on %s%s", id, a.Name, c.Account, w.versions())
			}
		}
	}
	switch wall := a.wall(model); {
	case len(a.Next) > 0:
		answer, a.Next = a.Next[0], a.Next[1:]
	case now.Before(a.Pauses):
		answer.Shed, answer.Wait = true, max(time.Second, a.Pauses.Sub(now).Round(time.Second))
	case a.Lacks == model || slices.Contains(w.unserved, model):
		answer.Status = 400
	case wall != "":
		answer.Wall = wall
	case a.Misjudged && id == "": // the daemon's own question
		answer.Wall = allButFable
	case a.Takes > 0 && a.running >= a.Takes:
		answer.Shed = true
	case w.fault != nil && id != "":
		if answer = w.fault(id, try); answer.Shed && answer.Wait > 0 {
			a.Pauses = now.Add(answer.Wait) // it keeps its word
		}
	}
	w.lasted[id] += answer.Slow + 5*answer.Drips
	if answer.Cut || answer.Late {
		w.cut[id] = true
	}
	kind := "begun"
	switch {
	case answer.Blames:
		kind, w.blamed[id] = "blamed", answer.Status
	case answer.Late && answer.Inside != "": // it had begun
	case answer.Wall != "":
		kind = "wall"
	case answer.Shed:
		kind = "shed"
	case answer.Inside == "server_is_overloaded":
		kind = "busy" // the model has no room, whichever account asks
	case answer.Status != 0 || answer.Drop || answer.Inside != "": // nothing of an answer came
		kind = "fault"
	}
	if kind == "begun" {
		a.waiting = false
	}
	if id != "" {
		a.turned = now
	}
	call := Call{At: now, Turn: id, Account: a.Name, Model: model, Kind: kind}
	if kind == "begun" && id != "" {
		for _, other := range w.accounts {
			if other.full(model, now) {
				call.Full = append(call.Full, other.Name)
			}
		}
		if model == spark && a.Spark > 0 {
			a.Spark += w.burn
			w.calls = append(w.calls, call)
			return answer
		}
		cost := w.burn
		if w.plans {
			cost /= a.size()
		}
		call.Credits = a.goesOn(model) && (a.Week >= 100 || a.Five >= 100)
		if !a.Codex {
			plan := *a
			plan.Credits, plan.Unlimited = 0, false
			answer.Extra = plan.wall(model)
			call.Credits = a.goesOn(model) && answer.Extra != ""
		}
		if call.Credits {
			if !a.Unlimited {
				a.Credits = max(0, a.Credits-cost)
			}
			if !a.Codex {
				w.tape.line("  a turn costs money as extra usage of %s", a.Name)
				if !a.mayPay {
					w.judge.broke(paidLast, "%s costs money as extra usage of %s, and nobody has said that it may", id, a.Name)
				}
			}
			w.calls = append(w.calls, call)
			return answer
		}
		a.Week += cost
		a.lasts(now)
		a.Five += cost / w.five
		if strings.Contains(model, "fable") {
			a.Fable += cost / 0.5
		}
	}
	w.calls = append(w.calls, call)
	return answer
}

func (w *World) turn(rw http.ResponseWriter, r *http.Request, a *Account, id string, body []byte, now time.Time) {
	var ask struct{ Model string }
	_ = json.Unmarshal(body, &ask)
	path := "messages"
	if a.Codex {
		path = "responses"
	}
	w.tape.call(path, a.Name, r, body)
	answer := w.next(a, id, ask.Model, now)
	h := rw.Header()
	if !a.Codex {
		if answer.Wall == "" {
			a.tells(now, false)
		}
		state, limit := "allowed", cmp.Or(answer.Wall, answer.Extra)
		if limit != "" {
			state = "rejected"
		}
		h.Set("Anthropic-Organization-Id", a.organization())
		h.Set("Anthropic-Ratelimit-Unified-Overage-In-Use", fmt.Sprint(answer.Extra != ""))
		h.Set("Anthropic-Ratelimit-Unified-Status", state)
		type meter struct {
			used  float64
			rolls time.Time
		}
		meters := map[string]meter{"5h": {a.Five, a.FiveRolls}, "7d": {a.Week, a.WeekRolls}, "7d_oi": {a.Fable, a.fableRolls()}}
		if a.Nova > 0 {
			meters["7d_nova"] = meter{a.Nova, a.WeekRolls}
		}
		for name, m := range meters {
			p, state := "Anthropic-Ratelimit-Unified-"+name, "allowed"
			if limit == name || limit == allButFable && name != "7d_oi" {
				state, m.used = "rejected", 100
			}
			h.Set(p+"-Status", state)
			h.Set(p+"-Utilization", fmt.Sprintf("%.2f", float64(min(int(m.used), 100))/100))
			h.Set(p+"-Reset", fmt.Sprint(m.rolls.Unix()))
		}
	}
	resets := int(a.WeekRolls.Sub(now).Seconds())
	switch answer.Wall {
	case "5h":
		resets = int(a.FiveRolls.Sub(now).Seconds())
	case "7d_oi":
		resets = int(a.fableRolls().Sub(now).Seconds())
	}
	a.running++
	a.most = max(a.most, a.running)
	w.mu.Unlock()
	defer func() { w.mu.Lock(); a.running--; w.mu.Unlock() }()
	if answer.Hold != nil {
		select {
		case <-answer.Hold:
		case <-r.Context().Done():
			return
		}
	}
	if answer.Slow > 0 {
		time.Sleep(answer.Slow)
	}
	fail := func(status int, kind, message string) {
		h.Set("Content-Type", "application/json")
		rw.WriteHeader(status)
		_ = json.NewEncoder(rw).Encode(map[string]any{"type": "error", "error": map[string]any{"type": kind, "message": message, "resets_in_seconds": resets}})
	}
	switch {
	case answer.Page:
		h.Set("Content-Type", "text/html; charset=UTF-8")
		rw.WriteHeader(answer.Status)
		_, _ = rw.Write([]byte("<html><head><title>Just a moment...</title></head><body>Bad gateway</body></html>"))
		return
	case answer.Drop:
		drop(rw)
		return
	case answer.Wall != "" && (a.Meters == byUse || a.WorkspaceFull):
		h.Set("Content-Type", "application/json")
		rw.WriteHeader(429)
		_ = json.NewEncoder(rw).Encode(map[string]any{"error": a.atItsLimit(0)})
		return
	case answer.Wall != "" && a.Codex:
		fail(429, "usage_limit_reached", "The usage limit has been reached")
		return
	case answer.Wall != "":
		h.Set("Retry-After", fmt.Sprint(resets))
		fail(429, "rate_limit_error", "This request would exceed your account's rate limit. Please try again later.")
		return
	case answer.Shed && answer.Wait > 0:
		h.Set("Retry-After", fmt.Sprint(int(answer.Wait.Seconds())))
		fail(429, map[bool]string{false: "rate_limit_error", true: "rate_limit_exceeded"}[a.Codex], fmt.Sprintf("Please try again in %ds.", int(answer.Wait.Seconds())))
		return
	case answer.Shed && a.Codex:
		fail(429, "rate_limit_exceeded", "Rate limit reached for requests. Please try again in 1s.")
		return
	case answer.Shed:
		fail(429, "rate_limit_error", "Too many requests at once")
		return
	case answer.Status != 0 && answer.Type != "":
		if answer.Wait > 0 {
			h.Set("Retry-After", fmt.Sprint(int(answer.Wait.Seconds())))
		}
		h.Set("Content-Type", "application/json")
		rw.WriteHeader(answer.Status)
		_ = json.NewEncoder(rw).Encode(map[string]any{"type": "error", "error": map[string]any{"type": answer.Type, "code": answer.Type, "message": "The provider says no: " + answer.Type}})
		return
	case answer.Status == 400:
		fail(400, "invalid_request_error", fmt.Sprintf("The '%s' model is not supported when using Codex with a ChatGPT account.", ask.Model))
		return
	case answer.Status == 529:
		if answer.Wait > 0 {
			h.Set("Retry-After", fmt.Sprint(int(answer.Wait.Seconds())))
		}
		fail(529, "overloaded_error", "Overloaded")
		return
	case answer.Status != 0:
		fail(answer.Status, "api_error", "Internal server error")
		return
	}
	h.Set("Content-Type", "text/event-stream")
	out, flush := io.Writer(rw), rw.(http.Flusher).Flush
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") { // the providers do, for whoever offers it
		h.Set("Content-Encoding", "gzip")
		z := gzip.NewWriter(rw)
		defer z.Close()
		out, flush = z, func() { z.Flush(); rw.(http.Flusher).Flush() }
	}
	all := events(a, ask.Model, answer)
	if w.plans {
		answer.Drips = 5 * answer.Drips / time.Duration(max(1, len(all)-1)) // Codex says less, and takes as long
	}
	for i, e := range all {
		if answer.Cut && i == 3 {
			drop(rw)
			return
		}
		if i > 0 && answer.Drips > 0 {
			time.Sleep(answer.Drips)
		}
		var t struct{ Type string }
		_ = json.Unmarshal([]byte(e), &t)
		fmt.Fprintf(out, "event: %s\ndata: %s\n\n", t.Type, e)
		flush()
	}
}

// events is an answer as it streams.
func events(a *Account, model string, answer Answer) []string {
	if a.Codex {
		if answer.Inside == "server_is_overloaded" && !answer.Late { // OpenAI says this before anything else
			return []string{`{"type":"response.failed","response":{"id":"resp_1","error":{"code":"server_is_overloaded","message":"Selected model is at capacity. Please try a different model."}}}`}
		}
		if answer.Late && answer.Inside != "" {
			return []string{`{"type":"response.created","response":{"id":"resp_1"}}`, fmt.Sprintf(`{"type":"response.output_text.delta","delta":"hello from %s"}`, a.Name), fmt.Sprintf(`{"type":"response.failed","response":{"id":"resp_1","error":{"code":%q,"message":"The provider failed"}}}`, answer.Inside)}
		}
		if answer.Inside != "" {
			return []string{`{"type":"response.created","response":{"id":"resp_1"}}`, fmt.Sprintf(`{"type":"response.failed","response":{"id":"resp_1","error":{"code":%q,"message":"The provider failed"}}}`, answer.Inside)}
		}
		return []string{`{"type":"response.created","response":{"id":"resp_1"}}`, fmt.Sprintf(`{"type":"response.output_text.delta","delta":"hello from %s"}`, a.Name), `{"type":"response.output_text.done"}`,
			`{"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`}
	}
	failed := fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":"The provider failed"}}`, answer.Inside)
	if answer.Inside != "" && !answer.Late {
		return []string{failed}
	}
	whole := []string{fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":%q,"content":[],"usage":{"input_tokens":10,"cache_creation_input_tokens":300,"cache_read_input_tokens":9000,"cache_creation":{"ephemeral_5m_input_tokens":100,"ephemeral_1h_input_tokens":200},"output_tokens":1}}}`, model),
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello from %s"}}`, a.Name),
		`{"type":"content_block_stop","index":0}`, `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`, `{"type":"message_stop"}`}
	if answer.Inside != "" {
		return append(whole[:3], failed)
	}
	return whole
}

// socketLasts is after how long OpenAI ends a socket, by the page of its API on them. Codex knows that error, and opens another.
const socketLasts = time.Hour

// atItsLimit is how OpenAI refuses a turn over a limit. A seat that is billed by use is told neither its plan nor a time.
func (a *Account) atItsLimit(left int) map[string]any {
	if a.Meters == byUse || a.WorkspaceFull {
		return map[string]any{"type": "usage_limit_reached", "message": "Your workspace has reached its limit", "rate_limit_reached_type": "workspace_member_usage_limit_reached"}
	}
	return map[string]any{"type": "usage_limit_reached", "message": "The usage limit has been reached", "plan_type": a.Plan, "resets_in_seconds": left}
}

var upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

// socket is Codex's WebSocket: one for a session, and each turn is a message on it.
func (w *World) socket(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	a, down := w.who(r), w.down
	w.leaks("chatgpt.com, by socket,", r.Header)
	if down {
		w.mu.Unlock()
		drop(rw)
		return
	}
	refuse := Answer{}
	if !a.lets(r, time.Now()) {
		refuse.Status = 401
	} else if len(a.Next) > 0 && a.Next[0].Status > 0 {
		refuse, a.Next = a.Next[0], a.Next[1:]
	}
	if refuse.Status != 0 {
		w.tape.line("  provider refuses a socket of %s: %d", nameOf(a), refuse.Status)
		w.mu.Unlock()
		http.Error(rw, `{"error":{"type":"refused","message":"refused"}}`, refuse.Status)
		return
	}
	w.tape.line("  provider opens a socket as %s", a.Name)
	w.mu.Unlock()
	c, err := upgrader.Upgrade(rw, r, nil)
	if err != nil {
		return
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(socketLasts))
	for n := 1; ; n++ {
		_, m, err := c.ReadMessage()
		if late, _ := err.(net.Error); late != nil && late.Timeout() {
			_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"websocket_connection_limit_reached","message":"Responses websocket connection limit reached (60 minutes). Create a new websocket connection to continue."}}`))
			return
		}
		if err != nil {
			return
		}
		var ask struct{ Model string }
		_ = json.Unmarshal(m, &ask)
		id := turnID.FindString(string(m))
		w.mu.Lock()
		now := time.Now()
		a.roll(now)
		if id == "" {
			w.unbidden = append(w.unbidden, unbidden{at: now, account: a.Name, what: "a question on a socket of chatgpt.com", words: string(m)})
		}
		w.tape.line("  provider socket turn as %s", a.Name)
		answer := w.next(a, id, ask.Model, now)
		left := int(a.WeekRolls.Sub(now).Seconds())
		if answer.Wall == "5h" {
			left = int(a.FiveRolls.Sub(now).Seconds())
		}
		w.mu.Unlock()
		if answer.Hold != nil {
			<-answer.Hold
		}
		if answer.Slow > 0 {
			time.Sleep(answer.Slow)
		}
		said, full := events(a, ask.Model, answer), string(must1(json.Marshal(map[string]any{"type": "error", "status": 429, "error": a.atItsLimit(left)})))
		switch {
		case answer.Drop:
			return
		case answer.Wall != "":
			said = []string{full}
		case answer.Status == 400 && answer.Type == "":
			said = []string{fmt.Sprintf(`{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"The '%s' model is not supported when using Codex with a ChatGPT account."}}`, ask.Model)}
		case answer.Shed:
			said = []string{fmt.Sprintf(`{"type":"error","status":429,"error":{"type":"rate_limit_exceeded","code":"rate_limit_exceeded","message":"Rate limit reached for requests. Please try again in %ds."}}`, max(1, int(answer.Wait.Seconds())))}
		case answer.Status != 0:
			said = []string{fmt.Sprintf(`{"type":"error","status":%d,"error":{"type":%q,"code":%q,"message":"The provider failed"}}`, answer.Status, cmp.Or(answer.Type, "server_error"), cmp.Or(answer.Type, "server_error"))}
		}
		for i, e := range said {
			if answer.Cut && i == 2 {
				return
			}
			if answer.Late && answer.Inside == "" && i == 2 {
				e = full
			}
			if w.plans && i > 0 {
				time.Sleep(5 * answer.Drips / time.Duration(len(said)-1))
			}
			if c.WriteMessage(websocket.TextMessage, []byte(strings.Replace(e, "resp_1", fmt.Sprint("resp_", n), 1))) != nil { // each answer has its name
				return
			}
			if answer.Late && i == 2 {
				break
			}
		}
	}
}

func nameOf(a *Account) string {
	if a == nil {
		return "nobody"
	}
	return a.Name
}

// drawn is a number from 0 to 1 that only its words decide, so a turn meets the same fault in whatever order turns come.
func drawn(words ...any) float64 {
	h := fnv.New64a()
	fmt.Fprint(h, words...)
	x := h.Sum64()
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	return float64(x>>11) / (1 << 53)
}

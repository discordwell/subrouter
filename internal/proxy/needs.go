package proxy

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/selectacct"
)

// Need is what only the person can do now. Nobody keeps one: it stands while it is
// true, so no restart, no second worker and no other machine tells it again.
type Need struct {
	Kind  string `json:"kind"`  // reset, box, pool or login, which the owner agreed to on 2026-12-23, and no others
	About string `json:"about"` // the account, the box or the provider
	// Do is what to do, empty where nothing can be done. A command in it is typed here
	// as it stands, whichever machine the account is on. It does what the line says and
	// nothing else, also when it is typed twice or too late.
	Do    string `json:"do,omitempty"`
	Words string `json:"words"`
}

// Line is what the person reads. What to do comes first, since a narrow window cuts
// the end off.
func (n Need) Line() string {
	if n.Do == "" {
		return n.Words
	}
	return n.Do + ": " + n.Words
}

// needsPerson is every kind of line, and whether it needs a person. One that does not is not shown. Three stand here as needs
// that no person can end, or only time: the owner is asked about them (2026-12-29).
var needsPerson = map[string]bool{
	"reset":          true,
	"lost reset":     true, // nobody can use it any more
	"box":            true,
	"pool":           true, // it says until when to wait, or to add an account
	"login":          true,
	"given-up login": true, // it ended long ago, and nobody signed in
}

const (
	// poolLow is the share of its week under which an account is nearly empty. A
	// five-hour limit comes back by itself.
	poolLow = 0.05
	// loginCall is how long before a login's date its line comes: two days before
	// it may end. The line counts each login that LoginEndsSoon has by then, so
	// that one sitting renews them all. One that ended longer ago was given up.
	loginCall = 5 * 24 * time.Hour
	// ResetByHand is how long before its end a reset is named that no daemon claims by
	// itself, and what `sr claude reset NAME --expiring` takes for the end. One that a
	// daemon claims, or that nobody can use, is named in its last minutes.
	ResetByHand = 24 * time.Hour
)

// heldAccount is an account's row, the box that holds it, "" for this machine, and
// when that box said so.
type heldAccount struct {
	AccountUsageStatus
	box  string
	at   time.Time
	gone bool // that box is, so no command reaches the account
}

// refuses is why the account takes no new chat, one of selectacct.Verdict*.
func (a heldAccount) refuses(reason string) bool {
	return a.Normalized != nil && a.Normalized.NewSession != nil && a.Normalized.NewSession.Reason == reason
}

func (a heldAccount) claimsItself() bool {
	return a.AutoReset != nil && a.AutoReset.Mode == AutoResetReal.String() && !a.refuses(selectacct.VerdictPinOnly)
}

// shut: no sign-in opens the account. The provider restricts it, its organization
// allows no such login, its file may not be read, or it is the person's own Codex
// login, which nobody serves.
func (a heldAccount) shut() bool {
	return signInIsNoUse.MatchString(a.Error+a.LoginUnusable) || a.RevokedKind == agentclaude.CredentialDeathOrgOAuthDisallowed || a.NotServingReason != ""
}

// loginEnded: only a new sign-in brings the login back, as the table says too.
func (a heldAccount) loginEnded() bool {
	repair, known := loginRepairs[a.Provider]
	return a.ID != "" && known && a.AuthMode == repair.mode &&
		!a.shut() && (!a.RevokedSince.IsZero() || SignInHelps(a.Error) || SignInHelps(a.LoginUnusable))
}

// worked is when a login that ended was last known to work.
func (a heldAccount) worked(now time.Time) (last time.Time) {
	for _, at := range []time.Time{a.LoginWorkedAt, a.UsageFetchedAt, a.RevokedSince, a.LoginEndsAt} {
		if at.After(last) && at.Before(now) {
			last = at
		}
	}
	return last
}

// address is a Codex account's, whose record may have a name that says nothing.
func (a heldAccount) address() string {
	if a.Provider != accounts.ProviderCodex {
		return ""
	}
	return CodexLoginEmail(a.Email, a.Label, a.ID)
}

// reset is the command that uses the account's next saved reset. It names the machine too
// where another one has the name, and never an address that two accounts share.
func (a heldAccount) reset(all []heldAccount) string {
	name, place := cmp.Or(a.address(), a.ID), ""
	for _, b := range all {
		switch same := b.Provider == a.Provider && (b.ID == name || b.address() == name); {
		case same && b.box != a.box:
			place = " --server " + cmp.Or(a.box, "local")
		case same && b.ID != a.ID:
			name = a.ID
		}
	}
	return fmt.Sprintf("sr %s reset %s%s", a.Provider, name, place)
}

// meters are the account's as they were read. Those of a mark that the daemon has set
// since are none (MeasuredWindows).
func (a heldAccount) meters() map[autoResetMeter]autoResetReading {
	windows := a.Windows
	if a.MeasuredWindows != nil {
		windows = a.MeasuredWindows
	}
	return autoResetReadingsIn(a.Provider, windows, cmp.Or(a.UsageFetchedAt, a.at))
}

// NextReset is the saved reset of a row that ends first, and what keeps a claim from
// using that one now, "" for nothing. A claim uses the one that the provider names: of
// OpenAI's that is this one, and of Anthropic's often another, which may last for weeks.
// fromClaim is that the row goes by what a claim left, and by no reading yet.
func NextReset(provider accounts.Provider, resets []accounts.HeldReset, block *accounts.ComplimentaryResetInfo, fromClaim bool) (first accounts.HeldReset, hindered string) {
	if len(resets) == 0 {
		return first, "it holds none"
	}
	first = soonestReset(resets)
	switch {
	case fromClaim:
		hindered = "its saved resets were not read since the last claim"
	case provider != accounts.ProviderClaude:
	case block != nil && strings.Contains(strings.ReplaceAll(block.NotUsableWhy, "next_grant_id: none", ""), "next_grant_id: "):
		hindered = "Anthropic uses another one of the account first"
	case block == nil || !block.Available || block.UsableNow == nil || !*block.UsableNow || block.NotUsableWhy != "":
		hindered = "Anthropic lets nobody use it now"
	}
	return first, hindered
}

func (a heldAccount) next() (first accounts.HeldReset, hindered string) {
	first, hindered = NextReset(a.Provider, a.Resets, a.ComplimentaryReset, a.ResetsFromClaim)
	if a.gone {
		hindered = a.box + " does not answer"
	}
	return first, hindered
}

// worthClaiming is the rule that the daemon claims by. A reset of a kind that it does
// not know, or of a meter that nobody has read, is for the person to judge.
func (a heldAccount) worthClaiming(reset accounts.HeldReset, ends, now time.Time) bool {
	kind := autoResetKindNamed(reset.Kind)
	reading, read := a.meters()[kind.meter()]
	if kind == autoResetKindUnknown || !read {
		return true
	}
	worth, _ := claimBeforeExpiry(kind, reading, ends, now)
	return worth
}

// needsOf reads them off the accounts' pages, the most urgent first.
func needsOf(own []AccountUsageStatus, boxes []PeerUsageView, now time.Time) []Need {
	var held []heldAccount
	for _, row := range own {
		held = append(held, heldAccount{row, "", now, false})
	}
	unread := false
	for _, box := range boxes {
		var rows []AccountUsageStatus
		unread = unread || json.Unmarshal(box.Accounts, &rows) != nil || rows == nil
		at, _ := time.Parse(time.RFC3339, box.AsOf)
		for _, row := range rows {
			held = append(held, heldAccount{row, box.Name, at, box.State == relay.Gone})
		}
	}
	needs := []Need{resetNeed(held, now), boxNeed(boxes), poolNeed(held, now), loginNeed(held, now)}
	return slices.DeleteFunc(needs, func(n Need) bool {
		return n.Words == "" || !needsPerson[n.Kind] || n.Kind == "pool" && unread // a box may have room that nobody knows of
	})
}

// dueAccount is one with something that ends then, hindered where nothing can be done.
type dueAccount struct {
	heldAccount
	ends     time.Time
	hindered string
}

func resetNeed(held []heldAccount, now time.Time) Need {
	var due []dueAccount
	for _, a := range held {
		reset, hindered := a.next()
		ends, dated := reset.Expires()
		lead := ResetByHand
		if _, known := reset.RestartsClock.Restarts(); known && a.claimsItself() || hindered != "" {
			lead = autoResetLastMinutes
		}
		if dated && ends.After(now) && ends.Sub(now) <= lead && (hindered == "" || needsPerson["lost reset"]) && !a.ResetsFromClaim && !a.loginEnded() && !a.shut() && a.worthClaiming(reset, ends, now) {
			due = append(due, dueAccount{a, ends, hindered})
		}
	}
	if slices.ContainsFunc(due, func(a dueAccount) bool { return a.hindered == "" }) {
		due = slices.DeleteFunc(due, func(a dueAccount) bool { return a.hindered != "" })
	}
	if len(due) == 0 {
		return Need{}
	}
	a := slices.MinFunc(due, func(a, b dueAccount) int { return a.ends.Compare(b.ends) })
	lost := "is lost at " + relay.Clock(a.ends.Round(time.Minute), now) + andMore(len(due)-1)
	if a.hindered != "" {
		return Need{"reset", a.ID, "", "a saved reset of " + cmp.Or(a.address(), a.ID) + " " + lost + ", and nothing can be done: " + a.hindered}
	}
	return Need{"reset", a.ID, a.reset(held) + " --expiring", "its saved reset " + lost}
}

func boxNeed(boxes []PeerUsageView) Need {
	var gone, words []string
	for _, box := range boxes {
		if box.State == relay.Gone {
			gone, words = append(gone, box.Name), append(words, box.Words)
		}
	}
	if gone == nil {
		return Need{}
	}
	about := strings.Join(gone, " and ")
	do := "look at " + about
	if len(gone) == len(boxes) { // only a provider answers here, so the network may be what keeps them out
		do += ", or try another network"
	}
	return Need{"box", about, do, strings.Join(slices.Compact(words), ", ")}
}

func poolNeed(held []heldAccount, now time.Time) Need {
	for _, of := range []accounts.Provider{accounts.ProviderClaude, accounts.ProviderCodex} {
		var back []time.Time // when each has its week again
		do, kept := "add an account with "+map[accounts.Provider]string{accounts.ProviderClaude: "sr claude addr", accounts.ProviderCodex: "sr codex add"}[of], ""
		for _, a := range held {
			if a.Provider != of || a.loginEnded() || a.shut() || a.refuses(selectacct.VerdictPinOnly) {
				continue
			}
			week, read := a.meters()[autoResetWeek]
			reset, hindered := a.next()
			refills := hindered == "" && autoResetKindNamed(reset.Kind).meter() == autoResetWeek
			switch {
			case !read || a.AuthMode != accounts.AuthModeOAuth: // it pays by use, or nobody has read it
				week.roll = now
			case a.refuses(selectacct.VerdictHoldout):
				kept = ", or its owner keeps what is left"
			case week.left >= poolLow || refills && a.claimsItself():
				week.roll = now
			case refills:
				do = "use a saved reset with " + a.reset(held)
			}
			back = append(back, week.roll)
		}
		if len(back) < 2 { // of a single one its own line says so
			continue
		}
		if first := slices.MinFunc(back, time.Time.Compare); first.After(now) {
			return Need{"pool", string(of), "wait until " + relay.Clock(first.Round(time.Minute), now) + ", or " + do, "every " + string(of) + " account has under 5% of its week left" + kept}
		}
	}
	return Need{}
}

// loginNeed names the login that ends first, or ended last. One that was given up long
// ago, or of which nobody knows when it worked, comes after all others.
func loginNeed(held []heldAccount, now time.Time) Need {
	var due []dueAccount
	for _, a := range held {
		switch ended := a.worked(now); {
		case a.gone:
		case a.loginEnded() && ended.Before(now.Add(-loginCall)):
			if needsPerson["given-up login"] {
				due = append(due, dueAccount{a, now.AddDate(1, 0, 0), ""})
			}
		case a.loginEnded():
			due = append(due, dueAccount{a, ended, ""})
		case !a.shut() && agentclaude.LoginEndsSoon(a.LoginEndsAt, now):
			due = append(due, dueAccount{a, a.LoginEndsAt, ""})
		}
	}
	slices.SortStableFunc(due, func(a, b dueAccount) int { return a.ends.Compare(b.ends) })
	first := slices.IndexFunc(due, func(a dueAccount) bool { return a.loginEnded() || !now.Before(a.ends.Add(-loginCall)) })
	if first < 0 {
		return Need{}
	}
	a, words := due[first], "its login no longer works" // refused, torn or run out
	if !a.loginEnded() {
		words = "its " + agentclaude.LoginEndWords(a.LoginEndsAt)
	}
	return Need{"login", a.ID, loginRepairs[a.Provider].command(a.heldAccount), words + andMore(len(due)-1)}
}

func andMore(n int) string {
	if n < 1 {
		return ""
	}
	return fmt.Sprintf(" (and %d more)", n)
}

// needs are those of this machine and of the boxes in views. They are nil until this
// machine's own accounts were read, and in the moment after each change to them. The
// rows that a daemon begins with are its last ones, and do not say why a login fails.
// Each need is an error in the log, whose handler joins one that stands.
func (s Server) needs(views []PeerUsageView) []Need {
	if s.AccountRef == nil {
		return nil
	}
	any := len(s.accountList()) > 0 // which notices that somebody signed in
	own, read := s.AccountRef.UsageStatusSnapshot()
	own = s.usageRows(own)
	if !read && any || slices.ContainsFunc(own, func(row AccountUsageStatus) bool {
		return row.AuthMode == accounts.AuthModeOAuth && row.AuthChecked && !row.AuthValid && row.Error == "" && row.RevokedSince.IsZero()
	}) {
		return nil
	}
	needs := needsOf(own, views, time.Now())
	for _, need := range needs {
		if s.Logger != nil && need.Do != "" {
			s.Logger.Error("a person is needed", "need", need.Kind, "about", need.About, "do", need.Do, "words", need.Words)
		}
	}
	return needs
}

// soonestReset is the entry of a list with one that expires first.
func soonestReset(list []accounts.HeldReset) accounts.HeldReset {
	next := list[0]
	soonest, dated := next.Expires()
	for _, entry := range list[1:] {
		if at, ok := entry.Expires(); ok && (!dated || at.Before(soonest)) {
			next, soonest, dated = entry, at, true
		}
	}
	return next
}

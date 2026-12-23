package proxy

import (
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// ResetDesk is one daemon's rules for saved resets, run on readings and a
// clock the caller hands it: which of its accounts it loads
// (chooseResetAccounts) and whether it claims at a limit (considerAutoReset).
// It sends nothing. internal/poolsim plays days through it; the daemon calls
// the same rules on its own rows.
type ResetDesk struct {
	needs   resetNeeds
	choices map[string]resetChosen
	gaps    map[string]resetGap
	codex   resetCodexHold
}

// DeskAccount is one account of the pool as its last reading gave it.
type DeskAccount struct {
	Provider accounts.Provider
	ID       string
	Windows  []accounts.UsageWindow
	ReadAt   time.Time
	// Resets is what the account holds, in the provider's order of use.
	Resets []accounts.HeldReset
	Burn   UsageBurn
	// Reserve is the owner's holdout, as a share of the week.
	Reserve float64
	// Own marks an account of the desk's daemon: only those are chosen.
	Own bool
	// ResetNext is budget.Choose's answer for it.
	ResetNext bool
}

func (a DeskAccount) nextReset() (accounts.HeldReset, bool) {
	switch {
	case len(a.Resets) == 0:
		return accounts.HeldReset{}, false
	case a.Provider == accounts.ProviderCodex:
		return soonestReset(a.Resets), true
	}
	return a.Resets[0], true
}

func (a DeskAccount) candidate() resetCandidate {
	c := resetCandidate{key: selectacct.ScoreKey(a.Provider, a.ID), provider: string(a.Provider), id: a.ID, label: a.ID,
		readings: autoResetReadingsIn(a.Provider, a.Windows, a.ReadAt), burn: a.Burn, resetNext: a.ResetNext}
	next, held := a.nextReset()
	switch {
	case a.Reserve > 0:
		c.out = "it has an owner's reserve"
	case !held:
		c.out = "it holds no saved reset"
	}
	c.next = next
	return c
}

func (d *ResetDesk) pool(all []DeskAccount, now time.Time) resetPool {
	var rows []usageBurnAccount
	var holders []resetHolder
	for _, a := range all {
		if len(a.Burn) > 0 {
			rows = append(rows, usageBurnAccount{pool: poolNameLocal, provider: string(a.Provider), id: a.ID, burn: a.Burn})
		}
		if holder, ok := resetHolderOf(string(a.Provider), a.ID, a.Resets, a.Windows); ok {
			holders = append(holders, holder)
		}
	}
	return newResetPool(rows, holders, &d.needs, now)
}

// Choose is one background pass: the accounts the daemon loads for a saved
// reset now, by ScoreKey.
func (d *ResetDesk) Choose(all []DeskAccount, now time.Time) map[string]selectacct.ResetChoice {
	pool := d.pool(all, now)
	var weighed []resetWeighing
	for _, a := range all {
		if a.Own {
			weighed = append(weighed, pool.weigh(a.candidate()))
		}
	}
	choosing, gaps := chooseAcrossGaps(weighed, d.choices, d.gaps, d.codex, now)
	d.choices = make(map[string]resetChosen, len(choosing.choices))
	for key, choice := range choosing.choices {
		d.choices[key] = resetChosen{choice: choice}
	}
	d.gaps, d.codex = gaps, choosing.codex
	return choosing.choices
}

// Decide is the daemon's decision about a's next reset now, with a session
// waiting or warm on the account when demand is set. It decides as real mode
// does: whatever is left when the reset is about to expire, and otherwise at a
// limit, under the owner's 1% condition.
func (d *ResetDesk) Decide(all []DeskAccount, a DeskAccount, demand bool, now time.Time) AutoResetDecision {
	f := autoResetFacts{moment: autoResetOnAReading, demand: demand, poolAsks: true, nearEmpty: true, now: now,
		readings: autoResetReadingsIn(a.Provider, a.Windows, a.ReadAt)}
	next, held := a.nextReset()
	if held {
		f.next = autoResetNext{kind: autoResetKindNamed(next.Kind), expiresAt: next.ExpiresAt, what: next.RawType}
	} else {
		f.next.none = "it holds no saved reset"
	}
	if _, soon := aboutToExpire(f.next.expiresAt, now); soon {
		expiring := f
		expiring.moment, expiring.demand = autoResetBeforeExpiry, true
		if decision := decideAutoReset(expiring); decision.Verdict == AutoResetWouldClaim {
			return decision
		}
	}
	meter, spent := autoResetSpentMeter(a.Provider, f.readings)
	if !spent {
		return AutoResetDecision{Verdict: AutoResetNoClaim, Reason: "no meter is at its limit"}
	}
	f.readingMeter = meter
	decision := decideAutoReset(f)
	if decision.Verdict != AutoResetWouldClaim {
		return decision
	}
	spec, _ := accounts.ResetKindNamed(a.Provider, next.Kind)
	f.worth = d.pool(all, now).worth(string(a.Provider), spec, f, a.Burn)
	f.worth.next = a.ResetNext
	for _, other := range all {
		if other.Provider == a.Provider && other.ID != a.ID && unused(f.next.kind.meter(), autoResetReadingsIn(other.Provider, other.Windows, other.ReadAt)) {
			f.worth.ahead = unusedWords(f.next.kind.meter(), other.ID)
		}
	}
	return decideAutoReset(f)
}

// autoResetKindNamed is the inverse of autoResetKind.tableKind.
func autoResetKindNamed(kind accounts.ResetKind) autoResetKind {
	for _, k := range []autoResetKind{autoResetKindWeek, autoResetKindFable, autoResetKindCodexCredit} {
		if k.tableKind() == kind {
			return k
		}
	}
	return autoResetKindUnknown
}

// Record adds a reading of an account to the history, as the daemon does with
// each of its own.
func (h *UsageHistory) Record(provider accounts.Provider, id string, windows []accounts.UsageWindow, at time.Time) {
	h.observe(accounts.Account{ID: id, Provider: provider}, windows, at)
}

// Burn is the account's burn at now, by meter.
func (h *UsageHistory) Burn(provider accounts.Provider, id string, now time.Time) UsageBurn {
	return h.accountBurn(string(provider), id, now)
}

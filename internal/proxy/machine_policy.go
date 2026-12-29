package proxy

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/selectacct"
)

// The rule on how many machines may share an account (--sharing-policy), for a server that lends logins. A borrower calls the
// provider itself, so the provider sees each of them at an address of its own, and one subscription at many addresses reads as an
// account that is passed around:
//
//   - selectacct.MaxMachinesPerAccount machines at most use an account within bindingWindow, and
//   - one machine at a time, until leaseIdleTTL after its last request.
//
// One machine may use many accounts. No request waits for the disk here, but for one that takes a new place.
//
// 2026-12-29: it stays, and refuses nobody until somebody turns it on. A host of several teams is who will need it.

// MachinePolicyMode is what --sharing-policy says.
type MachinePolicyMode string

const (
	MachinePolicyOff     MachinePolicyMode = "off"
	MachinePolicyObserve MachinePolicyMode = "observe" // refuses nothing, and logs what it would have refused
	MachinePolicyEnforce MachinePolicyMode = "enforce"
)

const (
	bindingWindow = 30 * 24 * time.Hour
	// leaseIdleTTL is the one figure that can make a refusal: too short, and a machine loses its account in the middle of a chat;
	// too long, and a client that crashed keeps one.
	leaseIdleTTL = 10 * time.Minute
	// bindingFlushInterval is how often a machine that is known already is written down as seen.
	bindingFlushInterval = 5 * time.Minute
)

type machineBinding struct {
	MachineID string    `json:"machineId"`
	FirstSeen time.Time `json:"firstSeen"`
	LastSeen  time.Time `json:"lastSeen"`
}

// MachinePolicy is the record of one pool: which machines use its accounts. Nil is no rule. A record that cannot be read is an
// empty one, since a fault in the bookkeeping must never refuse a turn.
type MachinePolicy struct {
	mode MachinePolicyMode
	path string

	mu       sync.Mutex
	bindings map[string][]machineBinding // by selectacct.ScoreKey, the oldest first
	holders  map[string]machineBinding   // which machine uses an account now, in memory alone
	saved    time.Time
}

// NewMachinePolicy opens the record in stateDir. There is no rule where the server lends no login: it sends every turn itself then,
// so the provider sees one machine however many clients there are, and a preference for the accounts that a client had before would
// only leave a week that is about to end unspent.
func NewMachinePolicy(stateDir string, mode MachinePolicyMode, lends bool) *MachinePolicy {
	if !lends || mode == MachinePolicyOff {
		return nil
	}
	p := &MachinePolicy{mode: mode, path: filepath.Join(stateDir, "machine-bindings.json"), holders: map[string]machineBinding{}}
	if body, err := os.ReadFile(p.path); err != nil || json.Unmarshal(body, &p.bindings) != nil || p.bindings == nil {
		p.bindings = map[string][]machineBinding{}
	}
	return p
}

// forTenant is the same rule with a record of its own in dir: two teams may each have an account of one name.
func (p *MachinePolicy) forTenant(dir string) *MachinePolicy {
	if p == nil {
		return nil
	}
	return NewMachinePolicy(dir, p.mode, true)
}

// Bindings implements selectacct.MachineView.
func (p *MachinePolicy) Bindings(provider account.Provider, accountID string) (machines []string) {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, binding := range p.bindings[selectacct.ScoreKey(provider, accountID)] {
		if time.Since(binding.LastSeen) < bindingWindow {
			machines = append(machines, binding.MachineID)
		}
	}
	return machines
}

// LeaseHolder implements selectacct.MachineView.
func (p *MachinePolicy) LeaseHolder(provider account.Provider, accountID string) (string, bool) {
	if p == nil {
		return "", false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	holder, held := p.holders[selectacct.ScoreKey(provider, accountID)]
	if !held || time.Since(holder.LastSeen) > leaseIdleTTL {
		return "", false
	}
	return holder.MachineID, true
}

// Note takes down that a machine uses an account, and says whether that took a new place, which is gone for a month.
func (p *MachinePolicy) Note(provider account.Provider, accountID, machineID string) (taken bool) {
	if p == nil || machineID == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	key, now := selectacct.ScoreKey(provider, accountID), time.Now()
	p.holders[key] = machineBinding{MachineID: machineID, LastSeen: now}
	taken = true
	for i, binding := range p.bindings[key] {
		if binding.MachineID == machineID {
			p.bindings[key][i].LastSeen, taken = now, false
		}
	}
	if taken {
		p.bindings[key] = append(p.bindings[key], machineBinding{MachineID: machineID, FirstSeen: now, LastSeen: now})
	}
	if taken || now.Sub(p.saved) >= bindingFlushInterval {
		p.saveLocked(now)
	}
	return taken
}

// saveLocked writes the record, without the places whose month is over. No other process writes it.
func (p *MachinePolicy) saveLocked(now time.Time) {
	for key, all := range p.bindings {
		kept := all[:0]
		for _, binding := range all {
			if now.Sub(binding.LastSeen) < bindingWindow {
				kept = append(kept, binding)
			}
		}
		if p.bindings[key] = kept; len(kept) == 0 {
			delete(p.bindings, key)
		}
	}
	if body, err := json.MarshalIndent(p.bindings, "", "  "); err == nil && fsutil.WriteFileAtomic(p.path, body, 0o600) == nil {
		p.saved = now
	}
}

// Enforcing is whether the rule refuses, and does not only watch.
func (p *MachinePolicy) Enforcing() bool { return p != nil && p.mode == MachinePolicyEnforce }

// share applies the rule to the account that was chosen for a machine. Its error is a refusal, which only an enforced rule gives.
// The choice puts the accounts that are refused last, so where the one at the top is, all are. binds is false for a request that
// is served and takes no place.
func (s Server) share(account accounts.Account, machineID string, binds bool) error {
	if s.MachinePolicy == nil || machineID == "" {
		return nil
	}
	log := func(message string, more ...any) {
		if s.Logger != nil {
			s.Logger.Info(message, append([]any{"machine", machineID, "account", account.ID, "provider", string(account.Provider)}, more...)...)
		}
	}
	if reason, refused := (selectacct.Scheduler{}).WithMachine(machineID, s.MachinePolicy).MachineRefusal(account); refused {
		log("machine sharing decision", "mode", string(s.MachinePolicy.mode), "enforced", s.MachinePolicy.Enforcing(), "reason", reason)
		if s.MachinePolicy.Enforcing() {
			return fmt.Errorf("no account available to this machine: %s", reason)
		}
	}
	if binds && s.MachinePolicy.Note(account.Provider, account.ID, machineID) {
		log("machine bound to account", "bindings", len(s.MachinePolicy.Bindings(account.Provider, account.ID)), "cap", selectacct.MaxMachinesPerAccount)
	}
	return nil
}

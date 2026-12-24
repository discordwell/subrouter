package proxy

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

type accountSelectionOptions struct {
	allowFableAPIKeyPool bool
	ignoreForcedAccount  bool
	oauthOnly            bool
	preferredAccountID   string
	// pendingSessionCommit is set when an existing sticky assignment is
	// provisionally rerouted. Request-serving callers commit it only after the
	// replacement account succeeds; nil preserves eager assignment for direct
	// selection callers that have no upstream success boundary.
	pendingSessionCommit *bool
	// pendingSessionMoveReason, when set, receives why a provisional move
	// leaves its account (upstream #532), for the commit's log line.
	pendingSessionMoveReason *accountMoveReason
	// placementReservation is upstream's atomic pick-and-debit hand-off
	// (#651/#656). Selection here does not reserve: placement is the fork's
	// ranking (placeForSession, PATCHES §31) and the handler debits the
	// served account with NoteRouted, as before. Left nil, so the handler's
	// reservation stays nil.
	placementReservation **selectacct.PlacementReservation
	// sideChannel: the request is a side request (sideChannelRequest). It is
	// served on the conversation's pin unless that account is evicted, and
	// otherwise on a fresh pick -- but nothing is written: no pin, no sticky
	// re-pick, no machine binding, and a zero capacity so no comparator
	// can move the conversation on its behalf.
	sideChannel bool
	// forcedSwitch: the session's hold on a peer ended by force (P8). Its
	// local pin is a placeholder with no warmth to protect, so it re-ranks
	// like a cold session and the cross-pool ranking runs.
	forcedSwitch bool
	// mainModelChanged: this main-thread turn asks for another pool model
	// than the session's main model (PATCHES §114). Its prompt cache is per
	// model, so its pin has no warmth to protect: it re-ranks as forcedSwitch
	// does.
	mainModelChanged bool
	// crossPool, when set, makes every ranking this selection runs the ONE
	// cross-pool placement (placeAcrossPools, PATCHES §31 D7): the local
	// candidates and every eligible peer account, one comparator. Set by the
	// proxy handler only for a turn that may go to a peer; nil ranks this
	// daemon's own pool alone.
	crossPool *crossPoolRanking
	// placement is the turn's placement in flight (PATCHES §117): each
	// ranking selection runs, and a targeted turn's verdict, is chosen and
	// recorded in one step. Nil ranks on the scheduler's counts and records
	// nothing.
	placement *turnPlacement
}

// The trailing bool reports whether the SELECTED account is below
// the router's own eligibility predicate -- i.e. local is being drained rather than
// spent. Callers use it to give a peer pool first refusal. It is computed here
// because this is where the scheduler is narrowed by ForModel, and because a
// post-hoc Scheduler lookup defaults unknown accounts to fully healthy.
func (s Server) accountForSessionProviderWithOptions(provider accounts.Provider, agentType, sessionID string, r *http.Request, options accountSelectionOptions) (accounts.Account, string, string, routingCapacity, error) {
	userEmail := session.ExtractUserEmail(r)
	forcedAccountID := ""
	if !options.ignoreForcedAccount {
		// Strict: a malformed or conflicting selector is an error, never a
		// silent fall-through to ordinary routing.
		var err error
		forcedAccountID, _, err = session.ExtractAccountIDWithPresence(r)
		if err != nil {
			return accounts.Account{}, sessionID, userEmail, routingCapacity{}, fmt.Errorf("invalid forced account selector: %w", err)
		}
	}
	// A peer's target (PATCHES §31), read like the forced selector and losing
	// to it when both are present. Judged below, once the scheduler is built.
	targetAccountID := ""
	if !options.ignoreForcedAccount && forcedAccountID == "" {
		targetAccountID = targetAccountFromRequest(r)
	}
	model := session.ExtractModel(r, s.MaxBodyBytes)
	availableAccounts := filterAccountsForProvider(s.accountListContext(r.Context()), provider)
	if options.oauthOnly {
		availableAccounts = oauthAccounts(availableAccounts)
	}
	// The upstream prompt cache is per account, so moving a session to another
	// account re-bills its whole conversation prefix as uncached input. Record
	// where the session was before any branch can reassign it. The same read
	// seeds the sticky branch below.
	stored, hasAssignment := s.Sessions.Get(agentType, sessionID)
	// A record that names no account (a wait's, a main model's) places
	// nothing: the session is new here.
	hasAssignment = hasAssignment && stored.AccountID != ""
	previousAccountID := ""
	if hasAssignment {
		previousAccountID = stored.AccountID
	}
	if forcedAccountID != "" {
		account, ok := findAccount(availableAccounts, forcedAccountID)
		if !ok {
			return accounts.Account{}, sessionID, userEmail, routingCapacity{}, s.noAccount(provider, pinnedAccountNotFoundError{accountID: forcedAccountID})
		}
		if provider == accounts.ProviderCodex && codexOAuthRequiredPath(r.URL.Path) && account.AuthMode != accounts.AuthModeOAuth {
			return accounts.Account{}, sessionID, userEmail, routingCapacity{}, fmt.Errorf("requested account %q cannot be used for ChatGPT backend paths", forcedAccountID)
		}
		// A forced account is still bound by its owner's holdout: no session
		// starts or continues inside it, however it was asked for. Upstream's
		// strict selector has no such check; this one is the fork's (PATCHES
		// section 20).
		if s.scheduler().WithReserves(s.AccountReserves).InHoldout(schedulerAccountProvider(account.Provider), account.ID) {
			return accounts.Account{}, sessionID, userEmail, routingCapacity{}, pinnedAccountHeldOutError{accountID: forcedAccountID}
		}
		// An identity-only account serves the control plane and nothing else,
		// however it is asked for (control_plane.go).
		if !controlPlanePath(r.URL.Path) && s.identityOnlyAccount(account) {
			return accounts.Account{}, sessionID, userEmail, routingCapacity{}, fmt.Errorf("requested account %q answers only the control plane (SUBROUTER_IDENTITY_ONLY)", forcedAccountID)
		}
		if options.sideChannel {
			return account, sessionID, userEmail, routingCapacity{}, nil
		}
		s.logAccountMove(agentType, sessionID, model, previousAccountID, account.ID, provider, accountMoveForced, nil, false)
		assignment, err := s.Sessions.Put(agentType, sessionID, account.ID, userEmail)
		if err != nil {
			return accounts.Account{}, sessionID, userEmail, routingCapacity{}, err
		}
		s.chose(agentType, sessionID, account.ID, "", string(accountMoveForced))
		// Unmeasured on purpose -- see the sticky-reuse note below.
		return account, sessionID, assignment.UserEmail, routingCapacity{}, nil
	}
	if provider == accounts.ProviderClaude && controlPlanePath(r.URL.Path) {
		// One account answers every control-plane call, so the identity the
		// client caches cannot change between them. Deliberately NOT written to
		// s.Sessions: these requests carry no conversation, and binding one
		// would hand the next inference turn an account the scheduler never
		// chose. Claude's identity is the pin or nothing when the socket is
		// configured, and never a dead credential (control_plane.go). Without
		// a socket it falls through to normal selection only when no live
		// OAuth account exists at all, where there is nothing stable to pin to.
		identity := s.claudeControlPlaneIdentity(availableAccounts)
		switch {
		case identity.Account.ID != "":
			return identity.Account, sessionID, userEmail, routingCapacity{}, nil
		case s.IdentityPinRequired && identity.State == identityDead:
			// Dead as this daemon holds it. Its refresh reads the store first,
			// where a new sign-in shows up, and refreshSelectedAccount answers
			// 503 unless it comes back with a different, live credential:
			// nothing is sent upstream on the dead one.
			return identity.Pinned, sessionID, userEmail, routingCapacity{}, nil
		case s.IdentityPinRequired:
			return accounts.Account{}, sessionID, userEmail, routingCapacity{}, &controlPlaneIdentityError{
				State: identity.State, Account: strings.TrimSpace(s.IdentityAccountID),
			}
		}
	} else if controlPlanePath(r.URL.Path) {
		if account, ok := s.identityAccount(availableAccounts); ok {
			return account, sessionID, userEmail, routingCapacity{}, nil
		}
	}
	if provider == accounts.ProviderCodex && codexOAuthRequiredPath(r.URL.Path) {
		availableAccounts = oauthAccounts(availableAccounts)
	}
	if provider == accounts.ProviderClaude && !options.allowFableAPIKeyPool && s.claudeFableEnabled() && claudeFableModel(model) {
		// Fable order is subscription pool -> Bedrock -> dedicated API key, so
		// metered API-key pool accounts never preempt the Bedrock stage. With no
		// OAuth account usable, selection fails and the handler serves the
		// fallback chain directly.
		availableAccounts = oauthAccounts(availableAccounts)
	}
	if provider == accounts.ProviderCodex || provider == accounts.ProviderClaude || provider == accounts.ProviderKimi {
		s.refreshUsageScoresForRequest(r.Context())
	}
	if provider == accounts.ProviderClaude {
		s.ensureClaudeCreditKeys(availableAccounts)
	}
	base := s.scheduler()
	poolModel := model
	if provider == accounts.ProviderClaude {
		poolModel = claudePoolModel(model)
	}
	if poolModel != "" && s.Logger != nil && base.HasModelPool(poolModel) {
		s.Logger.Debug("model quota pool matched", "agent", agentType, "model", model, "pool", selectacct.ModelKey(poolModel))
	}
	// Machine identity for the sharing policy. On a loopback daemon this is
	// always 127.0.0.1 and the policy is inert; behind a tailnet it is the
	// peer's stable per-node address, which is the only field that
	// discriminates between clients.
	machineID := ""
	if s.MachinePolicy.Active() && r != nil {
		machineID = clientRemoteIP(r)
	}
	// ForModel, WithReserves, ScoreKey session counts, live counts and the
	// machine term: the one scheduler every routing view builds.
	scheduler := s.selectionSchedulerFrom(base, poolModel, machineID)
	// stickyScheduler decides whether a sticky session leaves its account;
	// scheduler ranks any account picked. They differ only for a Codex
	// conversation too large for the overload failover to move (§27).
	stickyScheduler := scheduler
	sizeKeptEstimate := int64(0)
	if provider == accounts.ProviderCodex && s.SchedulerRef != nil && (s.SchedulerRef.HasCapacityMarks() || len(s.restingCodex()) > 0) {
		// Capacity marks for this request's (model, tier) pool: they rank a
		// shedding account last within its tier and, repeated, release a
		// sticky session from it (PATCHES section 27). A resting account
		// only ranks last (§35.3). Attached here, not in
		// selectionSchedulerFrom, because only a request knows its tier. A
		// websocket upgrade names no model: it reads the marks of the model
		// its session's last capacity reroute marked.
		scheduler = s.withCapacityMarks(scheduler, provider, s.codexCapacityMarksModel(model, agentType, sessionID, r), codexCapacitySelectionTier(r, s.MaxBodyBytes))
		stickyScheduler, sizeKeptEstimate = s.codexStickyScheduler(r, scheduler)
	}
	// picked carries a placement decided before the shared tail (a cold sticky
	// session's replacement, or a caller's preferred account) into it, so the
	// machine policy, the eviction refusal and the assignment all judge the
	// account that is actually going to serve.
	var picked *accounts.Account
	if targetAccountID != "" {
		// Served on exactly the target or refused; never substituted, never
		// provisional (target_placement.go).
		return s.selectTargetedAccount(provider, agentType, sessionID, userEmail, model, targetAccountID,
			r, availableAccounts, scheduler, machineID, stored, hasAssignment, options)
	}
	if hasAssignment {
		assignment := stored
		if userEmail != "" && userEmail != assignment.UserEmail && !options.sideChannel {
			updated, err := s.Sessions.Put(agentType, sessionID, assignment.AccountID, userEmail)
			if err != nil {
				return accounts.Account{}, sessionID, userEmail, routingCapacity{}, err
			}
			assignment = updated
		}
		if userEmail == "" {
			userEmail = assignment.UserEmail
		}
		if account, ok := findAccount(availableAccounts, assignment.AccountID); ok {
			if sizeKeptEstimate > 0 && !options.sideChannel && scheduler.CapacityEvicting(schedulerAccountProvider(account.Provider), account.ID) {
				// Too large to move: stickyScheduler skips the eviction (§27).
				s.logFailoverKeptAccount("placement", agentType, sessionID, account.ID, sizeKeptEstimate)
			}
			// A side request reads the placement the last model turn left and
			// decides nothing: only eviction sends it elsewhere, and then
			// without moving the pin -- the next model turn does that.
			// A session on a pin-only account without its pin leaves it at its
			// next model turn (§98): the pool's work never stays there.
			pinOnly := scheduler.PinOnly(schedulerAccountProvider(account.Provider), account.ID)
			if options.sideChannel {
				if !scheduler.Evicted(schedulerAccountProvider(account.Provider), account.ID) {
					return account, sessionID, userEmail, routingCapacity{}, nil
				}
			} else if !options.forcedSwitch && !options.mainModelChanged && !pinOnly && (s.reuseStickyAssignmentAcross(agentType, sessionID, account, stickyScheduler, availableAccounts, options.crossPool) ||
				// Released by capacity eviction alone, but the pool has no
				// account that is not shedding and can hold it: stay (§27).
				// A forced switch (P8: the account refused or cannot serve)
				// skips both -- capacity keeping is about a shedding model, not
				// an account that is out. The check reads LOCAL accounts only,
				// as on origin/main: a peer's capacity marks are not published,
				// so "a peer account would not shed" is not something this
				// daemon can know, and staying keeps the cache.
				s.keepCapacityEvictedSession(agentType, sessionID, account, stickyScheduler, availableAccounts)) {
				s.logStickyReuse(agentType, sessionID, account, scheduler)
				// Keeps UpdatedAt tracking use (the store coalesces the writes), so
				// the session store's retention prune sees a session in use as
				// recent. A side request never gets here: it writes nothing.
				s.touchSessionBestEffort(agentType, sessionID)
				// Warmth is worth protecting only while the account can still
				// answer. Prompt-cache warmth is per ACCOUNT, so moving a live
				// conversation re-pays the cold-cache cost on every turn it
				// was supposed to save -- but an account that cannot serve has
				// no warmth left to protect, only a queue for a 429.
				//
				// A WARM session (either provider) gets exactly the stickiness a
				// delegated one gets on the peer: it stays until its account is exhausted
				// (reuseStickyAssignmentAcross returns false above) or a turn actually
				// fails, and a below-floor verdict does not move it. That verdict
				// is mostly the 5h burn projection, which trips on accounts with
				// most of their week left; handing it to the peer comparator
				// moved live conversations off local accounts at 76% headroom and
				// cold-cached them, while the peer side had no equivalent exit.
				// Measured 2026-09-10..24: 437 warm local->remote moves, 126k
				// requests served remote afterwards.
				//
				// A cold session has no cache to protect, so it still offers a
				// below-floor account to the peer comparator. That path is what
				// keeps a session from sitting on a spent account while the peer
				// holds capacity: measured on the live pool, 647 of 1184
				// decisions in ten minutes stayed local when this returned a
				// zero value unconditionally.
				//
				// The shared keyless Codex bucket is never warm here (see
				// sharedCodexFallbackBucket): a below-floor account under it is
				// always offered, as before the merge.
				stickyCapacity := routingCapacity{}
				warm := account.AuthMode == accounts.AuthModeOAuth &&
					!sharedCodexFallbackBucket(agentType, sessionID) &&
					s.sessionWarm(agentType, sessionID)
				switch {
				case warm:
					options.crossPool.keep(crossPoolKeptWarm, "warm")
				case options.crossPool.rankedAlready():
					// A cold session its provider re-ranks (Claude,
					// migrateIdleSessionAcross): it was just ranked against every
					// local AND peer account and its own account won, so the
					// cross-pool decision is already made (P9). The capacity is
					// reported for the decision line only.
					stickyCapacity = s.routingCapacityFor(base, scheduler, account)
					s.chose(agentType, sessionID, account.ID, "", "")
				case s.routingCapacityFor(base, scheduler, account).BelowFloor:
					// A cold session its provider retains (Codex, the shared
					// keyless bucket) on an account below the floor is still
					// offered to the peers, as it always was -- now through
					// the one ranking: this account against every eligible
					// peer account.
					stickyCapacity = s.routingCapacityFor(base, scheduler, account)
					if _, err := s.placeForSession(scheduler, []accounts.Account{account}, options.crossPool, options.placement, "cold"); err != nil {
						options.crossPool.invalidate()
					}
				default:
					options.crossPool.keep(crossPoolKeptColdRetained, "cold")
				}
				return account, sessionID, userEmail, stickyCapacity, nil
			}
			// The session leaves its account. There is no "keep it on a
			// constrained account" branch here beyond the capacity half,
			// keepCapacityEvictedSession above (upstream's constrainedMoveGated
			// is the one knob of providerSelectionPolicy, selection_policy.go,
			// not taken): reuseStickyAssignmentAcross already
			// returned true for everything short of an eviction, a capacity
			// eviction with somewhere better to go, or a cold session the
			// ranking wants elsewhere. A side request lands
			// here only when its pin is evicted: it is served on this pick, and
			// the tail returns before anything is written.
			// The ONE ranking (D7): every local account and, on a turn that may
			// go to a peer, every eligible peer account. candidate is the best
			// LOCAL account either way -- what serves the turn if no peer does.
			// The local half is placeableAccounts' set (PATCHES section 28): a
			// Claude account whose credential store is in a silent streak is not
			// a destination while an answering one can take the session. The
			// ranking remembers this filtered set, so a recompute after a
			// refusal (P6) never re-offers a silent account either.
			// Why it leaves, read off the one forced/transient table
			// (account_switch.go): evicted, or released by two consecutive
			// "model at capacity" answers with somewhere better to go
			// (PATCHES section 27) -- both forced, both a re-rank across
			// every pool (P8) -- or merely cold.
			state := "cold"
			leave := classifyAccountSwitch(accountSwitchEvidence{
				Evicted:         evictionCause(scheduler, account),
				CapacityEvicted: stickyScheduler.CapacityEvicting(schedulerAccountProvider(account.Provider), account.ID),
			})
			switch {
			case options.forcedSwitch:
				state = "forced"
			case leave.Kind == switchForced && leave.Reason == "capacity_evicted":
				state = "capacity_evicted"
			case leave.Kind == switchForced:
				state = "evicted"
			case options.mainModelChanged:
				state = "main_model_changed"
			case scheduler.FableHeld(schedulerAccountProvider(account.Provider), account.ID):
				state = sessionStateFableHeld
			}
			placement, pickErr := s.placeForSession(scheduler, placeableAccounts(availableAccounts, func(candidate accounts.Account) bool {
				return selectionRefusesAccount(provider, scheduler, candidate)
			}), options.crossPool, options.placement, state)
			if pickErr != nil {
				return accounts.Account{}, sessionID, userEmail, routingCapacity{}, pickErr
			}
			if state == sessionStateFableHeld && !options.sideChannel {
				s.logFableHeldLeave(agentType, sessionID, model, account, placement)
				if placement.Local && placement.Account.ID == account.ID {
					// Every account that can take the turn is held too: the
					// session stays, touched as the sticky path touches it,
					// with no rewrite of its record.
					s.touchSessionBestEffort(agentType, sessionID)
					return account, sessionID, userEmail, routingCapacity{}, nil
				}
			}
			candidate := placement.Account
			at := schedulerAccountProvider(candidate.Provider)
			// Of an account of Codex a reading alone does not say that it is spent, but
			// one that awaits its reset is, and a turn that a box lends uses up none.
			awaits := scheduler.Exhausted(at, candidate.ID) && !scheduler.Evicted(at, candidate.ID)
			if selectionRefusesAccount(provider, scheduler, candidate) || awaits && s.remotePoolDelegated(agentType, sessionID) {
				// The whole pool is evicted: Pick ranks evicted accounts last but
				// still returns one, and the tail would refuse it. Refuse here
				// instead, before logging a "rerouting" to an account that is
				// never used, so the handler goes straight to its fallbacks.
				return accounts.Account{}, sessionID, userEmail, routingCapacity{}, s.poolExhaustedError(provider, availableAccounts, poolModel)
			}
			// A peer account can win the ranking while the session's own
			// account stays the best LOCAL one (P9): then nothing local moves
			// and there is no reroute to report -- the decision line says where
			// the turn went.
			if s.Logger != nil && !options.sideChannel && candidate.ID != account.ID {
				s.Logger.Info("rerouting cold sticky session from constrained account",
					"agent", agentType,
					"session", sessionID,
					"account", account.ID,
					"to_account", candidate.ID,
					"active", s.activeSession(agentType, sessionID),
					"usable_for_new_session", scheduler.UsableForNewSession(schedulerAccountProvider(account.Provider), account.ID),
					"evicted", scheduler.Evicted(schedulerAccountProvider(account.Provider), account.ID),
					"exhausted", scheduler.Exhausted(schedulerAccountProvider(account.Provider), account.ID),
					"capacity_evicting", scheduler.CapacityEvicting(schedulerAccountProvider(account.Provider), account.ID),
				)
			}
			picked = &candidate
		}
	}
	if picked == nil && options.preferredAccountID != "" {
		preferred, ok := findAccount(availableAccounts, options.preferredAccountID)
		// A preference is intentionally softer than a pin. If the preferred
		// account disappeared after the picker ran, or is evicted (spent, or
		// inside its owner's holdout, where no session may start), start on the
		// scheduler's current recommendation instead of failing the pooled
		// launch before a request.
		if ok && !scheduler.Evicted(schedulerAccountProvider(preferred.Provider), preferred.ID) &&
			!scheduler.QueueClosed(schedulerAccountProvider(preferred.Provider), preferred.ID) &&
			!scheduler.PinOnly(schedulerAccountProvider(preferred.Provider), preferred.ID) && !credentialStoreNotAnswering(preferred) {
			picked = &preferred
		}
	}
	var account accounts.Account
	if picked != nil {
		account = *picked
	} else {
		state := "new"
		if hasAssignment {
			// The pinned account is gone from the pool.
			state = "account_gone"
		}
		// placeableAccounts as at the sticky site above (PATCHES section 28).
		placement, err := s.placeForSession(scheduler, placeableAccounts(availableAccounts, func(candidate accounts.Account) bool {
			return selectionRefusesAccount(provider, scheduler, candidate)
		}), options.crossPool, options.placement, state)
		if errors.Is(err, selectacct.ErrNoAccounts) {
			err = s.noAccount(provider, err)
		}
		if err != nil {
			return accounts.Account{}, sessionID, userEmail, routingCapacity{}, err
		}
		if !options.sideChannel {
			s.logFableHoldKeptOff(agentType, sessionID, model, placement)
		}
		account = placement.Account
	}
	// Machine-sharing policy. Selection sorts refused accounts last rather than
	// dropping them, so a refusal here means every candidate was refused.
	//
	// Unlike the scheduler's usage view -- which is a hint and must never gate,
	// because stale scores produced bogus "no usable accounts" 503s -- binding
	// and lease state is local, authoritative, and cheap to read. It can gate.
	// But only in enforce mode, and only after a week of observation.
	if reason, refused := scheduler.MachineRefusal(account); refused {
		if s.Logger != nil {
			s.Logger.Info("machine sharing decision",
				"mode", string(s.MachinePolicy.Mode),
				"enforced", s.MachinePolicy.Enforcing(),
				"machine", machineID,
				"account", account.ID,
				"provider", string(account.Provider),
				"reason", reason,
			)
		}
		if s.MachinePolicy.Enforcing() {
			return accounts.Account{}, sessionID, userEmail, routingCapacity{},
				fmt.Errorf("no account available to this machine: %s", reason)
		}
	}
	// Record real usage, not considered options: this renews the lease and
	// refreshes or creates the binding. A side request is served, not placed,
	// so it binds nothing.
	if s.MachinePolicy.Active() && machineID != "" && !options.sideChannel {
		if isNew := s.MachinePolicy.Note(account.Provider, account.ID, machineID); isNew && s.Logger != nil {
			s.Logger.Info("machine bound to account",
				"machine", machineID,
				"account", account.ID,
				"provider", string(account.Provider),
				"bindings", len(s.MachinePolicy.Bindings(account.Provider, account.ID)),
				"cap", selectacct.MaxMachinesPerAccount,
			)
		}
	}
	// Pick only lands on an evicted account when nothing else is left. A spent
	// Claude window is refused outright; so, for every provider, is an account
	// inside its owner's holdout -- no session may START there. There is no
	// paid-overage substitute here: upstream's Claude extra-usage fallback
	// (2269757) is deliberately not wired into selection.
	if selectionRefusesAccount(provider, scheduler, account) {
		return accounts.Account{}, sessionID, userEmail, routingCapacity{}, s.poolExhaustedError(provider, availableAccounts, poolModel)
	}
	if account.AuthMode == accounts.AuthModeAPIKey && provider == accounts.ProviderClaude &&
		scheduler.Exhausted(schedulerAccountProvider(account.Provider), account.ID) {
		// Selection tiers rank a held-out key last, so picking one means
		// every Claude account is spent. Answer the pool-exhausted 503 now
		// rather than forwarding a request Anthropic will reject with a
		// billing 400 the client cannot fall back on (upstream #569/#598).
		return accounts.Account{}, sessionID, userEmail, routingCapacity{}, s.poolExhaustedError(provider, availableAccounts, poolModel)
	}
	// An account chosen for a reset takes new sessions below the floor on
	// purpose (PATCHES §95.2), and so does the last of a budget (§146), so
	// neither is reported.
	if account.AuthMode == accounts.AuthModeOAuth && !scheduler.RanksOnBudget() && !scheduler.UsableForNewSession(schedulerAccountProvider(account.Provider), account.ID) &&
		!scheduler.LoadsForReset(schedulerAccountProvider(account.Provider), account.ID) && s.Logger != nil {
		// Never refuse here based on the scheduler's view. Usage scores can be
		// stale: the per-request re-score reads usage through a cache that falls
		// back to stale "last good" data when the upstream usage endpoint
		// rate-limits, which made healthy accounts look exhausted and produced
		// bogus "no usable accounts" 503s while real quota existed. The
		// scheduler is a load-balancing hint, not a hard gate. Route the best
		// account and let the real upstream response drive per-request
		// usage-limit failover; a genuinely exhausted account surfaces the
		// upstream's own 429 instead of a premature rejection.
		s.Logger.Warn("selected OAuth account below new-session headroom; routing optimistically",
			"provider", provider,
			"account", account.ID,
			"exhausted", scheduler.Exhausted(schedulerAccountProvider(account.Provider), account.ID))
	}
	if options.sideChannel {
		// Served on this pick and placed nowhere: the conversation's first
		// model turn makes its own pick. A zero capacity keeps the comparator
		// from moving the conversation on a side request's behalf.
		return account, sessionID, userEmail, routingCapacity{}, nil
	}
	// Below the new-session floor means this pick is draining the pool rather
	// than spending it -- the endgame widening will hand back an account at 1%
	// quite happily. Computed here because `scheduler` is the ForModel-narrowed
	// one; asking a fresh Scheduler later defaults unknown accounts to fully
	// healthy (selectacct/scheduler.go:524) and silently answers "fine".
	//
	// The headroom NUMBER travels with the verdict because the floor alone
	// cannot answer "is the peer pool meaningfully healthier than this one?".
	// One measurement, one implementation. This was a duplicate of
	// routingCapacityFor that drifted the moment a field was added to only one
	// of them: Score was set on the sticky path and omitted here, so every
	// FRESH session carried an empty Score.AccountID, tripped the old
	// two-candidate peer decision's warm-session guard, and could never spill
	// -- exactly inverted from the bug that guard was written to fix.
	capacity := s.routingCapacityFor(base, scheduler, account)
	if options.crossPool != nil && !options.crossPool.rankedAlready() {
		// Placed without the pool-wide ranking -- a caller's preferred
		// account -- it still competes with every eligible peer account, as
		// it always did against the peer's best before §31.
		state := "new"
		if hasAssignment {
			state = "cold"
		}
		if _, err := s.placeForSession(scheduler, []accounts.Account{account}, options.crossPool, options.placement, state); err != nil {
			options.crossPool.invalidate()
		}
	}
	// Why the session leaves the account it held, for the move log and the
	// pending commit (upstream #532). The move rules themselves are the
	// fork's (PATCHES §20, §21, §27, §31); this only names them.
	moveReason := accountMovePlacement
	if previousAccountID != "" {
		if scheduler.Exhausted(schedulerAccountProvider(provider), previousAccountID) {
			moveReason = accountMoveExhausted
		} else if scheduler.CapacityEvicting(schedulerAccountProvider(provider), previousAccountID) {
			moveReason = accountMoveCapacity
		} else if options.mainModelChanged {
			moveReason = accountMoveMainModel
		} else if scheduler.FableHeld(schedulerAccountProvider(provider), previousAccountID) {
			moveReason = accountMoveFableHeld
		} else if !scheduler.UsableForStickySession(schedulerAccountProvider(provider), previousAccountID) {
			moveReason = accountMoveRetention
		}
	}
	if left := moveReason; !options.forcedSwitch {
		if stored.Chosen.On != "" && left != accountMoveMainModel {
			left = accountMovePlacement // it was on a peer, not on the pin here
		}
		options.placement.leaves(leftWords[string(left)])
	}
	here := options.crossPool == nil || options.crossPool.placement.Peer == nil
	if options.pendingSessionCommit != nil && previousAccountID != "" && previousAccountID != account.ID && !(options.mainModelChanged && here) {
		// Moving an existing session is provisional: the caller commits it
		// (compare-and-swap against previousAccountID) only once the new
		// account has answered 2xx, so a failed move leaves the session where
		// its cache is. A turn the peer ends up serving never commits it.
		// A turn on another model moves at once: where the cache of the model
		// before is, is on record (Assignment.Models), and a commit that came
		// after the chat had gone back there would take it away again.
		*options.pendingSessionCommit = true
		if options.pendingSessionMoveReason != nil {
			*options.pendingSessionMoveReason = moveReason
		}
		s.logAccountMove(agentType, sessionID, model, previousAccountID, account.ID, provider, moveReason, &scheduler, true)
		s.noteNewLocalSession(options.crossPool, scheduler, account, agentType, sessionID)
		return account, sessionID, userEmail, capacity, nil
	}
	s.logAccountMove(agentType, sessionID, model, previousAccountID, account.ID, provider, moveReason, &scheduler, false)
	assignment, err := s.Sessions.Put(agentType, sessionID, account.ID, userEmail)
	if err != nil {
		return accounts.Account{}, sessionID, userEmail, routingCapacity{}, err
	}
	if here {
		s.chose(agentType, sessionID, account.ID, "", "")
	}
	if previousAccountID != account.ID {
		// A new session here: it starts the account's week if that has not
		// started (PATCHES §86.2).
		s.noteNewLocalSession(options.crossPool, scheduler, account, agentType, sessionID)
	}
	return account, sessionID, assignment.UserEmail, capacity, nil
}

func selectionRefusesAccount(provider accounts.Provider, scheduler selectacct.Scheduler, account accounts.Account) bool {
	if account.AuthMode != accounts.AuthModeOAuth {
		return false
	}
	scoreProvider := schedulerAccountProvider(account.Provider)
	return (provider == accounts.ProviderClaude && scheduler.Exhausted(scoreProvider, account.ID)) ||
		scheduler.InHoldout(scoreProvider, account.ID) || scheduler.QueueClosed(scoreProvider, account.ID) ||
		scheduler.PinOnly(scoreProvider, account.ID)
}

func withoutClosedQueues(scheduler selectacct.Scheduler, candidates []accounts.Account) []accounts.Account {
	var out []accounts.Account
	for _, account := range candidates {
		if account.AuthMode == accounts.AuthModeOAuth && scheduler.QueueClosed(schedulerAccountProvider(account.Provider), account.ID) {
			continue
		}
		out = append(out, account)
	}
	return out
}

// placeableAccounts is the candidate set for a NEW placement -- a session with
// no account yet, one leaving an evicted account, a failover, a preference --
// without the Claude accounts whose credential store is in a silent streak
// (agentclaude.CredentialStoreNotAnswering). Such an account keeps its score,
// since its reads reached no verdict, and a kept score used to keep drawing
// new sessions onto a store that would not answer: each waited on the read and
// then answered 502 or went to the peer, turn by turn -- probed, 5 of 5 new
// sessions over 55 minutes while the next account sat idle.
//
// It is eligibility only, local to this pick. Nothing is marked, zeroed or
// evicted; the scheduler, the published status and every warm pin are
// untouched, so a warm session keeps its account through the silence (P8),
// and the first read that answers -- a warm turn, a sweep -- makes the account
// placeable again. When every candidate is silent the set is returned whole:
// a new session is then placed as before and answers the same marked 502, the
// peer's cue to serve it, rather than a local "no accounts" refusal.
//
// The same holds when every account whose store answers would be REFUSED by
// the caller's hard gate (refused: selection's spent-window/holdout refusal,
// or Evicted on a failover). The pick ranks refused accounts last but still
// returns one, and the caller then answers "no non-exhausted claude accounts"
// -- so dropping the silent ones from [a silent, b 5h-spent] turned a session
// that a could have served into a 503. A silent store is only a preference
// against an account; a refusal is a gate. Silent accounts are dropped only
// while at least one answering candidate passes that gate; otherwise the
// whole set is offered and the silent account gets its chance, which is also
// the read that ends its streak if the store has recovered.
//
// Each account's streak is read ONCE, and the count and the filter both use
// that reading. They used to read it twice, and a warm turn, a sweep or a
// reload on another goroutine can start a streak between the two: the count
// saw b answering, so the silent a was dropped, and the filter then dropped
// b as well, handing the pick an empty set -- `no claude accounts`, a 503 --
// in 17,823 of 5.77M calls under a concurrent reader (review r4, R4-1). With
// one reading the set always holds the answering account the count saw.
//
// Crosspool's forced-vs-transient classifier (D4b) must read none of this as a
// verdict: an account skipped here is not Evicted and not gone, a targeted turn
// at it still reaches its own refresh and comes back refresh_no_verdict, and a
// hold on it is kept. Only ErrCredentialUnavailable is forced. A peer that
// ranks this daemon's accounts for new sessions may skip a silent one the same
// way, and for the same reason only.
func placeableAccounts(candidates []accounts.Account, refused func(accounts.Account) bool) []accounts.Account {
	notAnswering := make([]bool, len(candidates))
	silent, answeringUsable := 0, 0
	for i, account := range candidates {
		notAnswering[i] = credentialStoreNotAnswering(account)
		if notAnswering[i] {
			silent++
		} else if !refused(account) {
			answeringUsable++
		}
	}
	if silent == 0 || answeringUsable == 0 {
		return candidates
	}
	out := make([]accounts.Account, 0, len(candidates)-silent)
	for i, account := range candidates {
		if !notAnswering[i] {
			out = append(out, account)
		}
	}
	return out
}

// evictionCause is Scheduler.Evicted as the switch table's evidence: the
// spent window or the owner's holdout, "" when the account is not evicted.
func evictionCause(scheduler selectacct.Scheduler, account accounts.Account) string {
	provider := schedulerAccountProvider(account.Provider)
	switch {
	case !scheduler.Evicted(provider, account.ID):
		return ""
	case scheduler.Exhausted(provider, account.ID):
		return selectacct.VerdictExhausted
	default:
		return selectacct.VerdictHoldout
	}
}

func credentialStoreNotAnswering(account accounts.Account) bool {
	return account.Provider == accounts.ProviderClaude && account.AuthMode == accounts.AuthModeOAuth &&
		account.Source != "" && agentclaude.CredentialStoreNotAnswering(account.Source)
}

// routingCapacityFor is the same measurement the post-selection path builds,
// factored out so the sticky path can report a pinned account honestly instead
// of returning a zero value.
//
// numbers from the ForModel-narrowed scheduler, freshness and the weekly window
// from the base one -- each from the only place that holds it.
func (s Server) routingCapacityFor(base, scheduler selectacct.Scheduler, account accounts.Account) routingCapacity {
	score := scheduler.ScoreFor(account.Provider, account.ID)
	headroom := score.Headroom
	if score.ShortHeadroom < headroom {
		headroom = score.ShortHeadroom
	}
	baseScore := base.ScoreFor(account.Provider, account.ID)
	now := time.Now()
	pace, paceOK := baseScore.WeeklyPace(now)
	secondsToRefresh, refreshOK := baseScore.SecondsToWeeklyReset(now)
	// The verdict's cause, as selection reads it: the raw score carries
	// neither the pace table nor the reset choices (PATCHES §110).
	endgame := scheduler.NewSessionVerdict(account.Provider, account.ID, now).BurndownCause != ""
	return routingCapacity{
		BelowFloor:       !scheduler.UsableForNewSession(account.Provider, account.ID),
		Headroom:         headroom,
		Pace:             pace,
		PaceOK:           paceOK,
		Endgame:          endgame,
		WeeklyOnly:       baseScore.WeeklyOnly,
		SecondsToRefresh: secondsToRefresh,
		RefreshOK:        refreshOK,
		Known:            baseScore.Fresh,
		// The whole score, so the local/remote decision runs the same
		// comparator selection just ran instead of re-deriving a worse one.
		// Headroom comes off the narrowed scheduler, everything else off base.
		Score: func() selectacct.Score {
			merged := baseScore
			merged.Headroom = headroom
			merged.ShortHeadroom = score.ShortHeadroom
			return merged
		}(),
	}
}

func (s Server) scheduler() selectacct.Scheduler {
	if s.SchedulerRef != nil {
		// No WithInflightCounts: upstream #449's in-flight headroom penalty
		// is not taken (an open session has spent nothing; LiveSessions
		// carries concurrency, PATCHES §10). InflightCounts stays
		// bookkeeping for diagnostics.
		return s.withIdentityOnlyOverlay(s.withClaudeCostOverlay(s.SchedulerRef.Get().
			WithLiveDebits(s.SchedulerRef.LiveDebits()))).WithPinOnlyAccounts(s.AccountRef.pinOnlyAccounts())
	}
	return s.withIdentityOnlyOverlay(s.withClaudeCostOverlay(s.Scheduler)).WithPinOnlyAccounts(s.AccountRef.pinOnlyAccounts())
}

// selectionSchedulerFrom builds THE scheduler selection uses. Every view that
// claims to show where traffic will go must build its scheduler here.
//
// This exists because it used to be assembled inline at the routing site while
// the pool board assembled its own — and the board's omitted ForModel,
// WithReserves and WithMachine while its doc comment claimed to be "the
// scheduler as ROUTING sees it… the only way the board and the router cannot
// disagree". They disagreed. The board published acct-p as rank 1 with the
// reason "inside its weekly roll window; that budget expires either way" while
// routing sent every request to a different account, and the contradiction cost
// an afternoon of chasing stickiness, machine bindings and reserves before the
// two ladders turned out to be different objects.
//
// A view that genuinely wants the unscoped ordering may pass an empty model,
// but it is then showing something other than routing and must say so rather
// than borrow routing's authority.
func (s Server) selectionSchedulerFrom(base selectacct.Scheduler, poolModel, machineID string) selectacct.Scheduler {
	scheduler := base.ForModel(poolModel)
	if s.Sessions != nil {
		// Keyed by ScoreKey(provider, id), like every other count upstream
		// builds: a Codex account and a Claude profile may share an email, and
		// bare-ID counts let one provider's sessions damp the other's placement.
		scheduler = scheduler.WithSessionCounts(SchedulerSessionCounts(s.Sessions))
	}
	if s.Sessions != nil {
		// Live concurrency, keyed the same way, so a running Claude session
		// never damps a Codex account sharing its email. The bare-ID
		// activeSessionCountsByAccount stays for the pool board, which looks
		// counts up by account ID.
		scheduler = scheduler.WithLiveSessionCounts(SchedulerActiveSessionCounts(s.Sessions, s.ActiveSessions))
	}
	// The machine term is gated HERE rather than at each call site, because a
	// caller that passes a machine ID the policy does not honour silently
	// re-arms a ranking term the router will not apply. That is exactly what
	// happened the first time: routing set the ID only when the policy was
	// active, the board passed clientRemoteIP unconditionally, and the board
	// went back to ranking on bindings that routing had stopped consulting --
	// a fresh divergence inside the change meant to end divergences.
	if !s.MachinePolicy.Active() {
		machineID = ""
	}
	if BudgetRouting() {
		scheduler = scheduler.WithBudgets(s.budgets(poolModel, time.Now())).RankOnBudget(true)
	}
	return scheduler.
		WithReserves(s.AccountReserves).
		WithMachine(machineID, s.MachinePolicy).
		WithClosedAccounts(s.admissionGate().closedAccounts()).
		WithResetChoices(s.rankedResetChoices())
}

// selectionScheduler is selectionSchedulerFrom against the current base.
func (s Server) selectionScheduler(poolModel, machineID string) selectacct.Scheduler {
	return s.selectionSchedulerFrom(s.scheduler(), poolModel, machineID)
}

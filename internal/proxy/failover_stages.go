package proxy

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/providers"
	"github.com/discordwell/subrouter/session"
)

// A paidWay answers a turn for money, once no plan and no credit of any machine does: Azure for Codex, and for Fable Bedrock and
// then a key of its own. A key that is an account of the pool needs none, since it stands last among the accounts (budget.Paid).
type paidWay struct {
	route string // as the transcript names it
	serve func(r *http.Request, body []byte, reason string) (*http.Response, bool)
	// standsIn: the plans have another model for the one that was asked for, which comes after this.
	standsIn bool
}

// PayHow lets turns cost money once nothing else has room, and PayExtraHow lets the extra usage of a Claude plan do so too.
const (
	PayHow      = "sr config set pay_when_plans_are_spent on"
	PayExtraHow = "sr config set pay_when_plans_are_spent extra_usage"

	// extraUsage is that way as sr status and a refusal name it.
	extraUsage = "the extra usage of a Claude plan"

	// extraUsageHeader is on an answer that Anthropic billed as extra usage, as upstream's daemon has it.
	extraUsageHeader = "X-Subrouter-Claude-Extra-Usage"
)

// takesExtraUsage has the client get an answer that Anthropic bills as extra usage, where somebody has said that it may cost money. The
// answer says all the same that the plan refuses the turn, at which Claude Code would stop, so that goes. It is taken also where another
// plan has room, since it is paid for: the reading that it brings has the chat's next turn go there.
func (t usageLimitRetryTransport) takesExtraUsage(response *http.Response, accountID string) bool {
	if t.provider != accounts.ProviderClaude || response.StatusCode/100 != 2 || !config.InForce().PaysExtraUsage() ||
		!strings.EqualFold(strings.TrimSpace(response.Header.Get("Anthropic-Ratelimit-Unified-Overage-In-Use")), "true") {
		return false
	}
	response.Header.Set("Anthropic-Ratelimit-Unified-Status", "allowed")
	response.Header.Set(extraUsageHeader, "true")
	if t.logger != nil {
		t.logger.Warn("a turn costs money", "way", "extra-usage", "agent", t.agent, "session", t.session, "account", accountID, "status", response.StatusCode)
	}
	return true
}

// PaidWaysOff names what is set up here for turns of provider on model and costs money by use, while no turn goes there by itself.
// Without a provider it names all of it.
func (s Server) PaidWaysOff(provider accounts.Provider, model string) (ways []string) {
	_, scarce := models.StandIn(model)
	off := func(of accounts.Provider) bool { return (provider == "" || provider == of) && !s.pays(of) }
	set := func(name string, here bool) {
		if here && !slices.Contains(ways, name) {
			ways = append(ways, name)
		}
	}
	codex, claude := off(accounts.ProviderCodex), off(accounts.ProviderClaude)
	set("Azure", codex && s.AzureCodex.configured())
	set("Bedrock", claude && s.Bedrock.configured() && (provider == "" || scarce))
	set("the key for Fable", claude && s.ClaudeFableAPIKey != "" && (provider == "" || scarce))
	for _, account := range s.accountList() {
		of := accountProviderOrCodex(account)
		set("an API key of OpenAI", codex && of == accounts.ProviderCodex && providers.PaidKey(account))
		set("an API key of Anthropic", claude && of == accounts.ProviderClaude && providers.PaidKey(account))
		// Of this a refusal speaks, and sr status does not: somebody has it from Anthropic, and has set nothing up here.
		set(extraUsage, provider == accounts.ProviderClaude && of == provider && !config.InForce().PaysExtraUsage() && s.SchedulerRef.RefreshSeed().ScoreFor(of, account.ID).Extra)
	}
	return ways
}

// paidWaysHint is what a refusal of r adds where money could have served it, or "".
func (s Server) paidWaysHint(r *http.Request, provider accounts.Provider) string {
	if _, pinned, _ := session.ExtractAccountIDWithPresence(r); pinned || servingAccountHidden(r) || s.CredentialBroker != nil {
		return ""
	}
	ways := s.PaidWaysOff(provider, session.ExtractModel(r, s.MaxBodyBytes))
	if len(ways) == 0 {
		return ""
	}
	how := PayHow
	if slices.Contains(ways, extraUsage) {
		how = PayExtraHow
	}
	return fmt.Sprintf("; set up here and not used, since it costs money by use: %s. \"%s\" has turns go there once no plan has room", strings.Join(ways, ", "), how)
}

// servePaid has a way that costs money answer the client. It is false, with the request as it was, where there is none or that
// has no answer.
func (s Server) servePaid(w http.ResponseWriter, r *http.Request, way *paidWay, reason string) bool {
	return way != nil && servedBy(w, r, way.route, func(w http.ResponseWriter, r *http.Request) bool {
		kept, err := keepBody(r)
		if err != nil {
			return false
		}
		body, err := kept.Bytes()
		if err != nil {
			return false
		}
		response, ok := way.serve(r, body, reason)
		if !ok {
			return false
		}
		if s.Logger != nil {
			s.Logger.Warn("a turn costs money", "way", way.route, "reason", reason, "status", response.StatusCode)
		}
		s.relayAnswer(w, r, response, nil)
		return true
	})
}

// fableFallbackResponse swaps the pool's give-up response for one of the stages
// after it: a peer account with Fable left (PATCHES §116), then what costs
// money, then the Opus quota pool on the same subscription, then the peer pool.
// Returns false when no stage is armed for this request or every stage
// declined, in which case the caller returns its original response.
//
// The Opus and peer stages move the chat. stays keeps it here: the refusal
// passes by itself (a short 429, or a 529, which every account and box would
// meet), or Anthropic takes this client on per-token keys alone. What passes
// costs nothing either, since the turn's front waits for it, but for a 529,
// which this daemon has waited for already.
func (t usageLimitRetryTransport) fableFallbackResponse(giveUp *http.Response, accountID, reason string, stays bool) (*http.Response, bool) {
	var fallback *http.Response
	ok := false
	stage := "remote_fable"
	if t.fablePeers != nil && !stays {
		fallback, ok = t.fablePeers(reason)
	}
	if !ok && t.pays != nil && (!stays || reason == "overload") {
		fallback, ok = t.pays(reason)
		stage = "chain"
	}
	if !ok && t.opusSubstitute != nil && !stays {
		fallback, ok = t.opusSubstitute(reason)
		stage = "opus"
	}
	if !ok && t.remotePool != nil && !stays {
		fallback, ok = t.remotePool(reason)
		stage = "remote"
	}
	if !ok {
		return nil, false
	}
	if t.logger != nil {
		giveUpStatus := 0
		if giveUp != nil {
			giveUpStatus = giveUp.StatusCode
		}
		// The remote stage gets its own line. The Fable message is a monitoring
		// contract asserted by the Fable tests, and it would be actively wrong
		// on a forwarded Codex request, which is neither Fable nor a chain stage.
		message := "serving claude fable via fallback chain"
		if stage == "remote" || stage == "remote_fable" {
			message = "local pool gave up; forwarded to remote pool"
		}
		t.logger.Warn(message,
			"agent", t.agent,
			"session", t.session,
			"account", accountID,
			"reason", reason,
			"stage", stage,
			"pool_status", giveUpStatus,
			"fallback_status", fallback.StatusCode)
	}
	if giveUp != nil && giveUp.Body != nil {
		_ = giveUp.Body.Close()
	}
	// The fallback chain is not the subscription account that produced the
	// rejected response, so prevent passive response capture from attributing
	// the fallback result to that account.
	return tagRoutedResponseAccount(fallback, accounts.Account{Provider: t.provider}), true
}

// onceStage lets a stage run once per client request. replayablePostRetryTransport
// wraps usageLimitRetryTransport on the OUTSIDE, so a network error replays the
// whole RoundTrip on the same transport value.
func onceStage(stage func(reason string) (*http.Response, bool)) func(string) (*http.Response, bool) {
	var ran atomic.Bool
	return func(reason string) (*http.Response, bool) {
		if ran.Swap(true) {
			return nil, false
		}
		return stage(reason)
	}
}

// forcedSwitchToPeer is owner rule P8 inside local failover: the account this
// turn was on was FORCED off it (a spent window, a dead credential), so the
// next account is chosen across every pool, not just this one. When a peer
// account outranks the local failover candidate, the peer serves the turn
// (targeted, through the same refusal loop as every entry point, with next
// still in every recompute) instead of the local retry. A transient switch --
// limited, not spent -- keeps today's local failover: nothing moved, so
// nothing is recomputed.
func (t usageLimitRetryTransport) forcedSwitchToPeer(giveUp *http.Response, accountID string, next accounts.Account, sw accountSwitch) (*http.Response, bool) {
	if sw.Kind != switchForced || t.crossPool == nil {
		return nil, false
	}
	fallback, ok := t.crossPool(next, sw.Reason)
	if !ok {
		return nil, false
	}
	if t.logger != nil {
		giveUpStatus := 0
		if giveUp != nil {
			giveUpStatus = giveUp.StatusCode
		}
		t.logger.Warn("forced off local account; a peer account outranks the local failover",
			"agent", t.agent,
			"session", t.session,
			"account", accountID,
			"reason", sw.Reason,
			"local_next", next.ID,
			"pool_status", giveUpStatus,
			"fallback_status", fallback.StatusCode)
	}
	if giveUp != nil && giveUp.Body != nil {
		_ = giveUp.Body.Close()
	}
	// Served by a peer, not by the account that produced the rejection: no
	// passive capture may attribute it to that account (see fableFallbackResponse).
	return tagRoutedResponseAccount(fallback, accounts.Account{Provider: t.provider}), true
}

// claudeCreditPoolExhausted503 answers a Claude give-up whose last account
// was an API key with a spent credit balance with sr's own 503 and the pool's
// next reset (upstream #598, #530), never Anthropic's billing 400. The 503 is
// no account's answer, so it carries an empty routed account like every
// fallback stage: nothing is marked on or debited to the account the turn
// started on, and the hold never holds it (PATCHES §58: "never held: ... an
// exhausted pool's 503").
func (t usageLimitRetryTransport) claudeCreditPoolExhausted503(giveUp *http.Response, req *http.Request) (*http.Response, bool) {
	if t.server == nil || t.provider != accounts.ProviderClaude {
		return nil, false
	}
	allCandidates := filterAccountsForProvider(t.server.accountListContext(req.Context()), t.provider)
	poolErr := t.server.poolExhaustedError(t.provider, allCandidates, t.poolModel)
	if giveUp != nil && giveUp.Body != nil {
		_ = giveUp.Body.Close()
	}
	return tagRoutedResponseAccount(t.server.poolExhaustedResponse(poolErr, req), accounts.Account{Provider: t.provider}), true
}

// admissionSpill picks the account a request should move to when its own
// account's admission queue is too long for it, which is longer for a warm one,
// whose chat is cached there (shouldSpill): the least-loaded Claude subscription
// account of the same auth mode that would admit it now and has headroom for
// the pool model. It returns false to keep the request where it is.
// movesSession is a spill that lands the
// session itself and must skip a closed queue as any placement does; a spill
// that leaves the pin where it is may still land on one.
func (t usageLimitRetryTransport) admissionSpill(ctx context.Context, accountID string, tried map[string]struct{}, warm, movesSession bool) (accounts.Account, *admissionLease, bool) {
	s := t.server
	if s == nil || s.admission == nil || s.CredentialBroker != nil || t.provider != accounts.ProviderClaude ||
		t.attempt == nil || !t.attempt.replayable() {
		return accounts.Account{}, nil, false
	}
	provider := schedulerAccountProvider(t.provider)
	if !s.admission.shouldSpill(admissionKeyFor(provider, accountID, t.poolModel), warm) {
		return accounts.Account{}, nil, false
	}
	all := filterAccountsForProvider(s.accountListContext(ctx), t.provider)
	authMode := accounts.AuthModeOAuth
	for _, candidate := range all {
		if candidate.ID == accountID {
			authMode = candidate.AuthMode
			break
		}
	}
	scheduler := s.withCapacityMarks(s.selectionScheduler(t.poolModel, ""), t.provider, t.poolModel, codexServiceTierFromContext(ctx))
	now := time.Now()
	skip := map[string]struct{}{}
	for {
		var best accounts.Account
		bestLoad := -1
		for _, candidate := range all {
			if candidate.ID == accountID || candidate.AuthMode != authMode {
				continue
			}
			if _, ok := tried[candidate.ID]; ok {
				continue
			}
			if _, ok := skip[candidate.ID]; ok {
				continue
			}
			candidateProvider := schedulerAccountProvider(candidate.Provider)
			if s.SchedulerRef != nil {
				if _, blocked := s.SchedulerRef.ExplicitBlockedUntilFor(candidateProvider, candidate.ID, t.poolModel, now); blocked {
					continue
				}
			}
			// Evicted is the one verdict for a spent window and the holdout
			// (it honours the §60 final-day release), applied to subscription
			// accounts as oauthRetryCandidate applies it; the spill starts this
			// request on the account, so it must not be either.
			if (candidate.AuthMode == accounts.AuthModeOAuth && scheduler.Evicted(candidateProvider, candidate.ID)) ||
				!scheduler.UsableForStickySession(candidateProvider, candidate.ID) || scheduler.PinOnly(candidateProvider, candidate.ID) {
				continue
			}
			if movesSession && candidate.AuthMode == accounts.AuthModeOAuth && scheduler.QueueClosed(candidateProvider, candidate.ID) {
				continue
			}
			free, load := s.admission.freeLoad(admissionKeyFor(candidateProvider, candidate.ID, t.poolModel))
			if !free {
				continue
			}
			if bestLoad < 0 || load < bestLoad {
				best, bestLoad = candidate, load
			}
		}
		if bestLoad < 0 {
			return accounts.Account{}, nil, false
		}
		// Another spiller may have taken the slot since freeLoad looked.
		lease, ok := s.admission.tryAcquire(admissionKeyFor(schedulerAccountProvider(best.Provider), best.ID, t.poolModel), admissionSessionKey{agent: t.agent, session: t.session})
		if !ok {
			skip[best.ID] = struct{}{}
			continue
		}
		if best.AuthMode == accounts.AuthModeAPIKey {
			return best, lease, true
		}
		refreshed, err := s.refreshAccount(ctx, best)
		if err != nil {
			lease.release()
			if ctx.Err() != nil {
				return accounts.Account{}, nil, false
			}
			skip[best.ID] = struct{}{}
			continue
		}
		return refreshed, lease, true
	}
}

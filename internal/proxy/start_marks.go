package proxy

import (
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// startMarkSetMessage is the log line of a new session that starts an account's
// week. The daemon then sends no turn of its own to start it (self_start_week.go).
const startMarkSetMessage = "weekly window not started; this new session starts its clock"

// noteNewSession marks account, a local account a new session was placed on,
// when scheduler (the ranking that placed it) read its week as unstarted.
func (s Server) noteNewSession(scheduler selectacct.Scheduler, account accounts.Account, agentType, sessionID string) {
	s.Traffic.count(countPlaced, account.Provider, account.ID, "")
	if s.SchedulerRef.NoteNewSession(scheduler, schedulerAccount(account)) && s.Logger != nil {
		s.Logger.Info(startMarkSetMessage, "agent", agentType, "session", sessionID, "account", account.ID,
			"provider", string(accountProviderOrCodex(account)))
	}
}

// noteNewLocalSession is noteNewSession for selection's own pick. When the
// cross-pool ranking sent the turn to a peer's account, the pick only holds
// the session's pin, so its mark waits until the turn comes back to it
// (noteDeferredLocalSession).
func (s Server) noteNewLocalSession(ranking *crossPoolRanking, scheduler selectacct.Scheduler, account accounts.Account, agentType, sessionID string) {
	if ranking != nil && ranking.ranked && ranking.placement.Peer != nil {
		ranking.localStart = &deferredLocalStart{scheduler: scheduler, account: account}
		return
	}
	s.noteNewSession(scheduler, account, agentType, sessionID)
}

// deferredLocalStart is selection's pick, kept while a peer's account is
// tried first.
type deferredLocalStart struct {
	scheduler selectacct.Scheduler
	account   accounts.Account
}

// noteDeferredLocalSession marks selection's pick once every peer attempt of
// the turn failed and the pick serves it.
func (s Server) noteDeferredLocalSession(ranking *crossPoolRanking, agentType, sessionID string) {
	if ranking == nil || ranking.localStart == nil {
		return
	}
	start := ranking.localStart
	ranking.localStart = nil
	s.noteNewSession(start.scheduler, start.account, agentType, sessionID)
	s.chose(agentType, sessionID, start.account.ID, "", "")
}

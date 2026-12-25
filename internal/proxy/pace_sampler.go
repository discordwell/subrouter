package proxy

import (
	"context"
	"math"
	"time"
)

type paceSamplerState struct {
	stays map[string]*refugeeStay
	dark  map[string]bool
}

func newPaceSamplerState() *paceSamplerState {
	return &paceSamplerState{stays: map[string]*refugeeStay{}, dark: map[string]bool{}}
}

// RunPaceSampler counts, every interval until ctx ends, the sessions with an
// admitted turn in flight on each local account and the agents that run here, by
// which the budget model knows what a session spends (SchedulerRef.Burned). It logs
// each refugee that goes dark with what it burned.
func (s Server) RunPaceSampler(ctx context.Context, every time.Duration) {
	if s.SchedulerRef == nil || every <= 0 {
		return
	}
	state := newPaceSamplerState()
	s.samplePace(time.Now(), state)
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.samplePace(time.Now(), state)
		}
	}
}

func (s Server) samplePace(now time.Time, state *paceSamplerState) {
	ref := s.SchedulerRef
	if s.ActiveSessions == nil && s.AccountRef != nil {
		s.ActiveSessions = s.AccountRef.sharedActiveSessions()
	}
	if s.admission == nil && s.AccountRef != nil {
		s.admission = s.AccountRef.sharedAdmission()
	}
	if s.claudeCosts == nil && s.AccountRef != nil {
		s.claudeCosts = s.AccountRef.claudeCostStore()
	}
	ref.ObserveLiveSessions(s.admission.admittedSessionCounts(), now)
	if s.ActiveSessions != nil {
		ref.NoteAgents(s.ActiveSessions.agents())
		_, subagents, ages := s.runningOn(now)
		ref.NoteAges(subagents, ages)
	}
	s.admission.logRisenCaps(now)
	if s.AccountRef != nil {
		s.noteScarcity(now)
	}
	if err := s.keepSessionBurn(s.AccountRef.lastReadings(), now); err != nil && s.Logger != nil {
		s.Logger.Warn("what sessions spend was not saved; a restart measures it anew", "path", s.SessionBurnFile, "error", err)
	}
	if s.Logger == nil {
		return
	}
	s.trackRefugeeStays(s.selectionScheduler("", ""), now, state)
}

func roundPace(value float64) float64 {
	return math.Round(value*1e4) / 1e4
}

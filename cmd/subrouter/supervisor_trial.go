//go:build !windows

package main

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
)

// onTrial is the build that sr update brought last. upgradeMu guards it.
type onTrial struct {
	trial
	file, version string
	silent        int  // looks in a row that it did not answer
	over          bool // its first minute, and it has answered since
	passed        bool // it was judged, and is good
	ended         bool // nobody looks any more
}

func (t *onTrial) report() *trialReport {
	if t == nil {
		return nil
	}
	now := time.Now()
	is := &trialReport{Good: t.passed, Over: t.passed || t.over, Says: t.words(now)}
	if !t.passed {
		is.Says += ", and its trial goes on (sr status)"
	}
	return is
}

// unsure is what a person should know of a build that serves and may be no good, "" where nothing speaks against it.
func (t *onTrial) unsure() string {
	switch {
	case t.mute || time.Since(t.began) < trialMost:
	case t.shown.IsZero():
		return fmt.Sprintf("Nothing shows yet that %s serves its clients. Since %s it %s", cmp.Or(t.version, "the new build"), t.began.Local().Format("15:04"), t.saw.Says)
	case t.saw.Fails > 0:
		return fmt.Sprintf("Since %s %s %s%s. Back to the build before: sr update previous", t.began.Local().Format("15:04"), cmp.Or(t.version, "the new build"), t.saw.Says, t.few())
	}
	return ""
}

// try puts the build that serves now on trial. before is what the one before it said, as far as that is known. Until its trial is over
// it stays in builds.json, with those by whom it is judged, so a restart of the service does not end that.
func (s *supervisor) try(before proxy.SettingsReport) {
	worker := s.activeWorker()
	t := &onTrial{trial: trial{before: before, served: s.known.Served, began: time.Now()}, file: worker.file}
	t.saw = proxy.Judge(before, t.served, proxy.SettingsReport{}, 0) // nothing so far
	if s.trial = t; !slices.Contains(s.known.Unproven, t.file) {
		s.known.Unproven = append(s.known.Unproven, t.file)
	}
	s.known.write()
	program := worker.command.Path
	go func() {
		version := versionOf(s.running, program)
		s.upgradeMu.Lock()
		t.version = version
		s.unlock()
		for every := trialEvery; ; {
			select {
			case <-s.running.Done():
				return
			case <-time.After(every):
			}
			page, err := s.pageOf(s.activeWorker(), trialSilence)
			s.upgradeMu.Lock()
			s.judge(t, page, err)
			ended := t.ended
			if time.Since(t.began) > trialMost {
				every = 15 * trialEvery
			}
			s.unlock()
			if ended {
				return
			}
		}
	}()
}

// tryAgain goes on with the trial of a build that comes to serve by itself before that was over: after a restart of the service, or
// where the one that came after it was taken back.
func (s *supervisor) tryAgain() {
	if slices.Contains(s.known.Unproven, s.activeWorker().file) && !s.trying() {
		s.try(proxy.SettingsReport{})
	}
}

// trying is whether the build that serves is still on trial.
func (s *supervisor) trying() bool {
	return s.trial != nil && !s.trial.ended && s.trial.file == s.activeWorker().file
}

// measure keeps whom the build that leaves had served, for the judgement of the next one. One that nobody has judged yet is no measure,
// and those of the build before it stay that.
func (s *supervisor) measure(leaves *workerGeneration, said proxy.SettingsReport) {
	if !slices.Contains(s.known.Unproven, leaves.file) || s.trying() && s.trial.passed {
		s.known.Served = proxy.ServedBy(said.Callers, s.known.Served)
	}
}

func (s *supervisor) judge(t *onTrial, page proxy.SettingsReport, silence error) {
	if !s.accepting() || s.trial != t || !s.trying() {
		t.ended = true
		return
	}
	now := time.Now()
	if silence != nil {
		if t.silent++; t.silent < 3 {
			return
		}
		silence = fmt.Errorf("%w: it does not answer the supervisor", errRefuses)
	} else {
		t.silent, silence = 0, t.trial.judge(page, now)
	}
	if silence != nil {
		s.takeBack(silence)
		return
	}
	t.over = now.Sub(t.began) >= trialMost
	if !t.passed && t.good(now) {
		t.passed = true
		slog.Info("the new build serves its clients", "version", t.version, "it", t.saw.Says)
	}
	since := t.began
	if t.shown.After(since) {
		since = t.shown
	}
	if t.passed && now.Sub(since) > trialWatch() {
		t.ended, s.known.Unproven = true, nil
		s.known.write()
	}
}

// takeBack has the build before serve again. One that turns its clients away lets go of the sockets as soon as the other one answers:
// they wait in the queue then until that is ready. Where it never answers, they still have this one.
func (s *supervisor) takeBack(why error) {
	worker := s.activeWorker()
	if program := s.refuse(why); program != "" {
		worker.turnsAway = errors.Is(why, errRefuses)
		s.bring(program, firstRest)
	}
}

// refuse ends the trial of the build that serves, and says which one is to serve instead: "" where there is none, and then it stays.
// A build that has the program's name already must not be started again by itself. One that has not is forgotten by itself, and only
// sr update and sr status need to know of it.
func (s *supervisor) refuse(why error) (program string) {
	t := s.trial
	is := refusedBuild{File: t.file, Version: cmp.Or(t.version, "the new build"), Why: why.Error(), At: time.Now(), TurnsAway: errors.Is(why, errRefuses)}
	if t.file == fileID(s.config.WorkerBin) {
		s.known.Refused = is
	} else {
		s.known.TakenBack = is
	}
	t.ended, s.known.Exits, s.known.Starts = true, nil, nil
	s.known.Unproven = slices.DeleteFunc(s.known.Unproven, func(file string) bool { return file == t.file })
	s.known.write()
	if program = s.wanted(); fileID(program) == t.file {
		slog.Error("the new build is no good, and no other is kept here", "do", "sr update <a build that serves>", "version", is.Version, "why", is.Why)
		return ""
	}
	slog.Error("the new build is taken back, and the one before serves", "do", "when it is mended: sr update", "version", is.Version, "why", is.Why)
	return program
}

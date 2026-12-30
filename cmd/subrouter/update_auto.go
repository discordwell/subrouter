package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/proxy"
)

// sr update --auto has each release come by itself. The manager of this machine's service types it once an hour (job): on a server the
// daemon's own user may not write the program, so the daemon could not do it. The file autoFile says when there is something to do.

// How soon GitHub is asked again after an answer, after a failure, and while another build is on trial or on its way.
const (
	autoEvery = 24 * time.Hour
	autoAgain = 6 * time.Hour
	autoBusy  = time.Hour
	// autoSilent is how long it may fail to look for a release until sr status speaks of it. A laptop is often without a network.
	autoSilent = 48 * time.Hour
)

const (
	autoFile = "auto-update.json"
	// autoOff is upstream's variable. Where the daemon's service or whoever types the command has it, no update comes by itself.
	autoOff = "SUBROUTER_NO_AUTO_UPDATE"
	// autoTyped is in the environment of the job, so that a run which has begun does not put a job back that somebody has just ended.
	autoTyped = "SUBROUTER_AUTO_UPDATE_JOB"
)

// autoState is what one run leaves the next.
type autoState struct {
	Next   time.Time         `json:"next"`             // nobody is asked before
	Well   time.Time         `json:"well"`             // when it last could look for a release
	Wrong  string            `json:"wrong,omitempty"`  // why it could not since then
	Failed map[string]string `json:"failed,omitempty"` // each release that was no good here, and why
}

// autoUpdate is the job on this machine and the folder of its daemon.
type autoUpdate struct {
	job
	folder string
	held   bool // by autoOff
}

func autoHere() autoUpdate {
	s, err := thisService()
	if err != nil {
		s = nil
	}
	return autoOf(s)
}

func autoOf(s service) autoUpdate {
	a := autoUpdate{folder: daemonFolder(), held: os.Getenv(autoOff) != ""}
	auto := job{of: s, name: "update"}
	if auto.called() == "" || !s.installed() {
		return a
	}
	was := s.places()
	a.folder, a.held = was.stateDir, a.held || was.env[autoOff] != ""
	a.job = job{of: s, name: auto.name, about: "Subrouter's newest release", words: []string{s.program(), "update", "--auto"}, hourly: true,
		env: map[string]string{"SUBROUTER_STATE_DIR": a.folder, autoTyped: "1"}, log: filepath.Join(a.folder, "logs", "auto-update.log")}
	return a
}

func (a autoUpdate) read() (state autoState) {
	body, _ := os.ReadFile(filepath.Join(a.folder, autoFile))
	_ = json.Unmarshal(body, &state)
	return state
}

func (a autoUpdate) write(state autoState) error {
	body, _ := json.MarshalIndent(state, "", "  ")
	return fsutil.WriteFileAtomic(filepath.Join(a.folder, autoFile), append(body, '\n'), 0o644)
}

// errBusy is that this is no moment for a new build: the one that serves is on trial, or somebody is just bringing another.
var errBusy = errors.New("not now")

// auto is sr update --auto, typed by a person or by the job. With off it ends the job.
func (r srRunner) auto(ctx context.Context, off bool) error {
	a, program := autoHere(), r.programOrSubrouter()
	if off {
		was := a.installed()
		if err := a.stop(); err != nil {
			return err
		}
		fmt.Fprintln(r.out, map[bool]string{true: "No release comes by itself any more", false: "No release came by itself, and none does"}[was])
		return nil
	}
	byJob := os.Getenv(autoTyped) != ""
	if a.held && byJob {
		return nil
	}
	if a.held {
		return fmt.Errorf("%s is set, in this shell or for the daemon's service, and says that no update comes by itself. Take it out there first", autoOff)
	}
	if !byJob {
		if _, err := r.updatable(ctx); err != nil {
			return err
		}
		was := a.installed()
		switch err := a.start(); {
		case errors.Is(err, errNoManager):
			fmt.Fprintf(r.out, "This looks for a release now, and nobody does it again by itself: %v\n", err)
		case err != nil:
			return err
		case !was:
			fmt.Fprintf(r.out, "From now on each release comes by itself. It is looked for once a day. To end that: %s update --auto off\n", program)
		}
	}
	state, now := a.read(), time.Now()
	if now.Before(state.Next) {
		if !byJob {
			fmt.Fprintf(r.out, "It was looked for already, and is again after %s\n", state.Next.Local().Format("Jan 2 15:04"))
		}
		return nil
	}
	state.Next = now.Add(autoBusy) // whoever comes meanwhile leaves it to this one
	if err := a.write(state); err != nil {
		return err
	}
	if byJob {
		fmt.Fprintf(r.out, "%s %s update --auto\n", now.UTC().Format(time.RFC3339), program)
	}
	err := r.bringNewest(ctx, a)
	state.Failed = a.read().Failed
	switch after := time.Now(); {
	case errors.Is(err, errBusy):
		state.Next = after.Add(autoBusy)
		fmt.Fprintf(r.out, "%v. It is looked for again in an hour\n", err)
		err = nil
	case isNoGood(err):
		state.Next, state.Well, state.Wrong = after.Add(autoEvery), after, ""
	case err != nil:
		state.Next, state.Wrong = after.Add(autoAgain), err.Error()
	default:
		state.Next, state.Well, state.Wrong = after.Add(autoEvery), after, ""
	}
	return errors.Join(err, a.write(state))
}

// bringNewest is sr update for a release that is newer than what serves and was never seen to fail here.
func (r srRunner) bringNewest(ctx context.Context, a autoUpdate) error {
	u, now, err := r.updateOf(ctx)
	if err != nil {
		return err
	}
	serves := u.before.Version
	if now.onlyTries() {
		return fmt.Errorf("%w: %s is still on trial", errBusy, serves)
	}
	newest, err := newestRelease(ctx)
	if err != nil {
		return err
	}
	if !newer(newest, serves) {
		fmt.Fprintf(r.out, "Nothing newer: %s serves, and the newest release is %s\n", serves, newest)
		if !releaseName.MatchString(serves) && !trialName.MatchString(serves) {
			fmt.Fprintf(r.out, "%s is no release, and none comes in its place by itself. To go to that one: %s update %s\n", serves, r.programOrSubrouter(), newest)
		}
		return nil
	}
	if why := now.refuses(newest); why != "" {
		a.fails(newest, why)
	}
	if why := a.read().Failed[newest]; why != "" {
		fmt.Fprintf(r.out, "%s is not tried again by itself, since it was no good here: %s\n", newest, why)
		return nil
	}
	if sameVersion(versionOf(ctx, u.previous()), newest) {
		fmt.Fprintf(r.out, "%s was here, and somebody went back from it. So it does not come by itself\n", newest)
		return nil
	}
	build, err := findBuild(ctx, newest, r.out)
	if err != nil {
		return err
	}
	return r.updateHere(ctx, wantedBuild{from: newest, kept: build, byItself: true})
}

// fails notes a release that was seen to be no good here, whoever brought it. One that cannot be noted is tried once more.
func (a autoUpdate) fails(release, why string) {
	state := a.read()
	if state.Failed == nil {
		state.Failed = map[string]string{}
	}
	state.Failed[release] = why
	_ = a.write(state)
}

// onlyTries is whether the build that serves is still on trial.
func (now supervisorStatus) onlyTries() bool {
	return slices.Contains(now.Unproven, now.Worker.File) || now.Unproven == nil && now.onTrial() != ""
}

// refuses is why the supervisor took a build of that version back, or "".
func (now supervisorStatus) refuses(version string) string {
	for _, one := range now.Refused {
		if one.File != "" && sameVersion(one.Version, version) {
			return cmp.Or(one.Why, "it was taken back")
		}
	}
	return ""
}

func sameVersion(one, other string) bool {
	return one != "" && strings.TrimPrefix(one, "v") == strings.TrimPrefix(other, "v")
}

// isNoGood is whether an update failed for what the build itself did, and not for a download or for what came between.
func isNoGood(err error) bool {
	return err != nil && !errors.Is(err, errStartedAnew) && (errors.Is(err, errRunsNot) || strings.Contains(err.Error(), stillServes) || strings.Contains(err.Error(), noGood))
}

// says is how it stands, for sr update --check: "" where nobody has turned it on.
func (a autoUpdate) says(program string) string {
	state := a.read()
	switch {
	case !a.installed():
		return ""
	case a.held:
		return "off, since " + autoOff + " is set"
	case state.Next.IsZero():
		return "on. To end that: " + program + " update --auto off"
	}
	return fmt.Sprintf("on, and the newest release is looked for again after %s. To end that: %s update --auto off", state.Next.Local().Format("Jan 2 15:04"), program)
}

// wrong is what sr status says of it, a line each, and nothing while all is well or where it is off. What the supervisor says of a
// build stands there already.
func (a autoUpdate) wrong(report proxy.SettingsReport, now supervisorStatus, program string) (lines []string) {
	if !a.installed() || a.held {
		return nil
	}
	state := a.read()
	for _, release := range slices.Sorted(maps.Keys(state.Failed)) {
		if newer(release, report.Version) && now.refuses(release) == "" {
			lines = append(lines, fmt.Sprintf("%s did not come by itself, and is not tried again: %s. To try it all the same: %s update %s", release, state.Failed[release], program, release))
		}
	}
	if state.Wrong != "" && time.Since(state.Well) > autoSilent {
		since := "It never could"
		if !state.Well.IsZero() {
			since = "It last could on " + state.Well.Local().Format("Jan 2")
		}
		lines = append(lines, fmt.Sprintf("sr update --auto can't look for a release: %s. %s", state.Wrong, since))
	}
	return lines
}

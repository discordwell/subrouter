//go:build !windows

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/discordwell/subrouter/internal/storepath"
)

// builds is what the supervisor remembers of the programs that it ran, in builds.json. Nobody else writes it.
type builds struct {
	// Control is its own socket, for sr while no daemon answers that could name it.
	Control string `json:"control"`
	// Starts are those of the service in the last ten minutes. A stop that was asked for, and another build, empty them.
	Starts []time.Time `json:"starts"`
	// Exits are those of workers that served, and the times when one fell silent. Another build empties them too.
	Exits []time.Time `json:"exits"`
	// Held is the file that was worker and supervisor for heldFor without a break.
	Held string `json:"held"`
	// Failed is each file that was seen to fail, and how. sr update keeps none as the build before, and none serves in the place of a
	// refused one while there is another.
	Failed map[string]string `json:"failed"`
	// Refused is the program that is not started again by itself.
	Refused refusedBuild `json:"refused"`
	// TakenBack is a build that failed its trial before it had the program's name. The next update that comes to serve empties it.
	TakenBack refusedBuild `json:"taken_back"`
	// Served is whom the last build that was judged had served (proxy.ServedBy), and Unproven the files of those that came since and
	// whose trial is not over.
	Served   map[string]bool `json:"served"`
	Unproven []string        `json:"unproven"`
}

func (b *builds) fails(file, why string) {
	failed := map[string]string{file: why} // a copy, since told has the other
	if len(b.Failed) < 20 {
		maps.Copy(failed, b.Failed)
	}
	b.Failed = failed
}

func (b *builds) serves(file string) {
	b.Failed = maps.Clone(b.Failed)
	delete(b.Failed, file)
}

func (b *builds) refused(file string) bool {
	return file != "" && (file == b.Refused.File || file == b.TakenBack.File)
}

// heldFor is how long a build has to serve until it is started again however often it fails. Before that its third failure in ten
// minutes brings the one before, and while it is on trial its first. A variable for tests.
var heldFor = func() time.Duration { return time.Hour }

func buildsPath() string { return filepath.Join(storepath.StateDir(), buildsFile) }

func readBuilds() (b builds) {
	raw, err := os.ReadFile(buildsPath())
	if err == nil {
		err = json.Unmarshal(raw, &b)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Error("builds.json can't be read, and what it knew of a refused build is lost", "do", "nothing, it is written anew", "error", err)
	}
	return b
}

// write goes over the old bytes, since a full disk has no room for a new file.
func (b *builds) write() {
	raw, _ := json.Marshal(b)
	raw = append(raw, strings.Repeat(" ", max(0, 24<<10-len(raw)))...)
	file, err := os.OpenFile(buildsPath(), os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = file.Write(raw)
		err = errors.Join(err, file.Truncate(int64(len(raw))), file.Close())
	}
	if err != nil {
		slog.Error("builds.json can't be written, so a build that dies at each start is not replaced by the one before", "do", "make room for it, or let the daemon's user write there", "error", err)
	}
}

// fileID names a program's file, whatever it is called: a rename and a second name keep it, and each build that is put there has
// another. It is "" where there is no file.
func fileID(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d-%d-%d", info.Sys().(*syscall.Stat_t).Ino, info.Size(), info.ModTime().UnixNano())
}

// wanted is the one rule for what runs: the program, or the build before where the program was refused. The next worker, the next
// start of the service and the change of build all ask it.
func (b *builds) wanted(program string) string {
	if file := fileID(program); file == "" || file != b.Refused.File {
		return program
	}
	for _, path := range []string{previousOf(program), provenOf(program)} {
		if file := fileID(path); file != "" && b.Failed[file] == "" {
			return path
		}
	}
	if fileID(previousOf(program)) != "" {
		return previousOf(program)
	}
	return program
}

// failing refuses the program at its third failure in ten minutes, if it never held and there is something to go back to.
func (b *builds) failing(program string, times []time.Time, why string) {
	file, before := fileID(program), fileID(previousOf(program))
	if len(times) < 3 || file == b.Held || file == b.Refused.File || before == "" || before == file {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b.Refused = refusedBuild{File: file, Version: versionOf(ctx, program), Why: why, At: time.Now()}
	b.fails(file, why)
	b.Exits, b.Starts = nil, nil // those of the other one count from here
	b.write()
	slog.Error("the program is refused, and the build before runs", "do", "when it is mended: sr update", "refused", b.Refused.Version, "why", why)
}

// lately adds now to the times of the last ten minutes.
func lately(times []time.Time, now time.Time) []time.Time {
	return append(slices.DeleteFunc(times, func(at time.Time) bool { return now.Sub(at) > yieldExitWindow || at.After(now) }), now)
}

// startAsWanted is the first thing that a supervisor does, before it reads its flags: what comes next may be what dies. A program
// that the service started for the third time makes way for the build before. That one supervises if it says that it can, and if it
// is started three times as well, the two take turns. One from before --check can't say it, so the refused one has the first turn then.
func startAsWanted(args []string) {
	check := append([]string{"supervise", "--check"}, args...)
	if i := slices.Index(args, "--"); i >= 0 {
		args = args[:i]
	}
	flags := flagsIn(args)
	_, checks := flags["check"]
	_, reloads := flags["reload"]
	program := flags["worker-bin"]
	if program == "" || checks || reloads {
		return
	}
	known := readBuilds()
	self, _ := os.Executable()
	own := fileID(self)
	if own != fileID(program) && own == fileID(known.wanted(program)) {
		return // the program has made way for this one, and has counted the start
	}
	known.Starts = lately(known.Starts, time.Now())
	known.write()
	known.failing(program, known.Starts, "it was started three times in ten minutes")
	wanted := known.wanted(program)
	if wanted == program {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), checkLimit)
	defer cancel()
	said, err := exec.CommandContext(ctx, wanted, check...).CombinedOutput()
	its := max(0, len(known.Starts)-1)/3%2 == 0
	switch knows := !strings.Contains(string(said), "not defined: -check"); {
	case err == nil && its, !knows && !its:
		err = syscall.Exec(wanted, os.Args, os.Environ())
	case err == nil:
		err = errors.New("it was started three times in ten minutes too")
	}
	slog.Error("the build before is not the supervisor, and the refused one goes on as that", "do", "sr update <a build that runs>", "said", string(said), "error", err)
}

// hold remembers the build that was worker and supervisor for heldFor.
func (s *supervisor) hold() {
	if !s.upgradeMu.TryLock() {
		return
	}
	defer s.unlock()
	worker := s.activeWorker()
	if s.accepting() && !workerAlreadyExited(worker) && worker.file == s.startedFrom && worker.file != s.known.Held && s.now().Sub(s.since) >= heldFor() {
		s.known.Held = worker.file
		s.known.serves(worker.file)
		s.known.write()
	}
}

// told is what supervisor-status goes by. It is a copy, since a change of worker has the lock for up to two minutes.
type told struct {
	known    builds
	unopened []string
	stays    string
	instead  string
	serves   string // fileID of the build that serves
	trial    *trialReport
	unsure   string // of the build on trial
}

func (s *supervisor) tell() {
	now := &told{known: s.known, unopened: slices.Clone(s.unopened), stays: s.stays, instead: s.instead, trial: s.trial.report()}
	if worker := s.activeWorker(); worker != nil && !worker.gone() {
		now.serves = worker.file
		if t := s.trial; t != nil && t.file == worker.file && (t.passed || !t.ended) {
			now.unsure = t.unsure()
		}
	}
	s.told.Store(now)
}

// unlock ends whatever changed the workers, or what is known of builds.
func (s *supervisor) unlock() {
	s.tell()
	s.upgradeMu.Unlock()
}

// says is what a person should know, a line each, and nothing while all is well. sr status prints it.
func (t *told) says(program string) (lines []string) {
	lines = append(lines, t.unopened...)
	refused := t.known.TakenBack
	if refused.File == "" && fileID(program) == t.known.Refused.File {
		refused = t.known.Refused
	}
	switch {
	case refused.File != "" && refused.File == t.serves:
		lines = append(lines, refused.line()+", and serves all the same: "+cmp.Or(t.instead, "no other build is kept here")+". To bring one that serves: sr update <a build>")
	case refused.File != "":
		lines = append(lines, refused.line()+", so the build before serves. When it is mended: sr update")
	}
	switch {
	case t.serves == "":
		lines = append(lines, "Nobody serves, and the supervisor tries again and again: "+t.instead)
	case t.instead != "" && refused.File != t.serves:
		lines = append(lines, t.instead+", so another build that is kept here serves. It is tried again")
	}
	for _, line := range []string{t.unsure, t.stays} {
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

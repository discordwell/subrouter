//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/discordwell/subrouter/internal/storepath"
)

// builds is what the supervisor remembers of the programs that it ran, in builds.json. Nobody else writes it.
type builds struct {
	// Starts are those of the service in the last ten minutes. A stop that was asked for, and another build, empty them.
	Starts []time.Time `json:"starts"`
	// Exits are those of workers that served, and the times when one fell silent. Another build empties them too.
	Exits []time.Time `json:"exits"`
	// Held is the file that was worker and supervisor for heldFor without a break.
	Held string `json:"held"`
	// Refused is the program that is not started again by itself.
	Refused struct {
		File    string    `json:"file"`
		Version string    `json:"version"`
		Why     string    `json:"why"`
		At      time.Time `json:"at"`
	} `json:"refused"`
}

// heldFor makes a build the one to go back to. Before that its third failure in ten minutes brings the one before. A variable for
// tests.
var heldFor = func() time.Duration { return time.Hour }

func buildsPath() string { return filepath.Join(storepath.StateDir(), "builds.json") }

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
	raw = append(raw, strings.Repeat(" ", max(0, 4096-len(raw)))...)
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

func previousOf(program string) string { return program + ".previous" }

// wanted is the one rule for what runs: the program, or the build before where the program was refused. The next worker, the next
// start of the service and the change of build all ask it.
func (b *builds) wanted(program string) string {
	if file := fileID(program); file != "" && file == b.Refused.File && fileID(previousOf(program)) != "" {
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
	b.Refused.File, b.Refused.Version, b.Refused.Why, b.Refused.At = file, versionOf(ctx, program), why, time.Now()
	b.write()
	slog.Error("the program is refused, and the build before runs", "do", "when it is mended: sr update", "refused", b.Refused.Version, "why", why)
}

// lately adds now to the times of the last ten minutes.
func lately(times []time.Time, now time.Time) []time.Time {
	return append(slices.DeleteFunc(times, func(at time.Time) bool { return now.Sub(at) > yieldExitWindow || at.After(now) }), now)
}

// startAsWanted is the first thing that a supervisor does, before it reads its flags: what comes next may be what dies. A program
// that the service started for the third time makes way for the build before.
func startAsWanted(args []string) {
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
	known.Starts = lately(known.Starts, time.Now())
	known.write()
	known.failing(program, known.Starts, "it was started three times in ten minutes")
	own, _ := os.Executable()
	if wanted := known.wanted(program); wanted != program && fileID(wanted) != fileID(own) {
		slog.Error("the build before does not start", "do", "sr update <a build that runs>", "error", syscall.Exec(wanted, os.Args, os.Environ()))
	}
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
		s.known.write()
	}
}

// told is what supervisor-status goes by. It is a copy, since a change of worker has the lock for up to two minutes.
type told struct {
	known    builds
	unopened []string
	stays    string
}

// unlock ends whatever changed the workers, or what is known of builds.
func (s *supervisor) unlock() {
	s.told.Store(&told{s.known, slices.Clone(s.unopened), s.stays})
	s.upgradeMu.Unlock()
}

// says is what a person should know, a line each, and nothing while all is well. sr status prints it.
func (t *told) says(program string) (lines []string) {
	lines = append(lines, t.unopened...)
	if refused := t.known.Refused; t.known.wanted(program) != program {
		lines = append(lines, fmt.Sprintf("%s was refused at %s (%s), so the build before serves. When it is mended: sr update", refused.Version, refused.At.Local().Format("15:04"), refused.Why))
	}
	if t.stays != "" {
		lines = append(lines, t.stays)
	}
	return lines
}

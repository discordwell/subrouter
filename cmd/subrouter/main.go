package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/discordwell/subrouter/internal/storepath"
)

func main() {
	program, args := filepath.Base(os.Args[0]), os.Args[1:]
	if program == "cx" { // its first name, which upstream's users have as a link
		program = "sr"
	}
	configureDefaultLogger(program, args)
	leave := configureDaemonLog(args)
	err := runForProgram(program, args)
	leave()
	if err != nil {
		os.Exit(commandExit(os.Stderr, "subrouter", err))
	}
}

// configureDefaultLogger opens the log of sr in the state folder, but not for a command that has a log of its own or may write
// nothing (quiet).
func configureDefaultLogger(program string, args []string) {
	if c, _ := find(program, args); c.is(quiet) {
		return
	}
	path := filepath.Join(storepath.StateDir(), "logs", "subrouter-cli.log")
	handler := newCLIFileLogHandler(path)
	slog.SetDefault(slog.New(handler))
}

func newCLIFileLogHandler(path string) slog.Handler {
	opts := &slog.HandlerOptions{Level: slog.LevelDebug}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return slog.NewTextHandler(io.Discard, opts)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return slog.NewTextHandler(io.Discard, opts)
	}
	return slog.NewTextHandler(file, opts)
}

// refusedCommand is a command that was not begun, because the word is gone or
// this shell could not finish it. Its text names the command.
type refusedCommand string

func (e refusedCommand) Error() string { return string(e) }

// commandExit prints a failed command's error and returns the exit status: 2 for
// a refusedCommand, which a script can tell from one that ran and failed (1).
func commandExit(w io.Writer, prefix string, err error) int {
	var refused refusedCommand
	if errors.As(err, &refused) {
		fmt.Fprintln(w, err)
		return 2
	}
	if errors.Is(err, flag.ErrHelp) {
		return 0 // the flags are printed
	}
	var quiet quietFailure
	if errors.As(err, &quiet) {
		return max(1, quiet.code)
	}
	fmt.Fprintln(w, prefix+":", err)
	var coded codedFailure
	if errors.As(err, &coded) {
		return coded.code
	}
	return 1
}

// codedFailure is an error with an exit status of its own. A script reads: 0 done,
// or yes; 1 could not find out, or nothing was changed; 2 asked wrongly, nothing
// sent; 3 the answer is no; 4 a reset was sent and its answer is lost, so look
// before you try again.
type codedFailure struct {
	error
	code int
}

func (e codedFailure) Unwrap() error { return e.error }

func askedWrongly(err error) error { return codedFailure{err, 2} }

func answerLost(err error) error { return codedFailure{err, 4} }

// quietFailure is exit 1, or code, for a command whose own output has already
// said why it failed, so a "subrouter: ..." line would say it twice. what is
// never printed by commandExit.
type quietFailure struct {
	what string
	code int
}

func (e quietFailure) Error() string { return e.what }

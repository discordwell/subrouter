package main

import (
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

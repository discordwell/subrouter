package main

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/discordwell/subrouter/internal/storepath"
)

func main() {
	program := filepath.Base(os.Args[0])
	configureDefaultLogger(program, os.Args[1:])
	if handled, err := runHiddenSessionCommand(program, os.Args[1:]); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, "subrouter:", err)
			os.Exit(1)
		}
		return
	}
	if program == "cx" {
		if err := cxAlias(os.Args[1:]); err != nil {
			os.Exit(commandExit(os.Stderr, "cx", err))
		}
		return
	}
	leave := configureDaemonLog(os.Args[1:])
	err := runForProgram(program, os.Args[1:])
	leave()
	if err != nil {
		os.Exit(commandExit(os.Stderr, "subrouter", err))
	}
}

func configureDefaultLogger(program string, args []string) {
	// Process-owned commands, including read-only isolation checks, must keep
	// the logger installed by their caller. Creating the CLI file handler calls
	// StateDir and creates durable state as a side effect.
	if shouldKeepProcessLogger(program, args) {
		return
	}
	path := filepath.Join(storepath.StateDir(), "logs", "subrouter-cli.log")
	handler := newCLIFileLogHandler(path)
	slog.SetDefault(slog.New(handler))
}

func shouldKeepProcessLogger(_ string, args []string) bool {
	return isCodexIsolationCheckCommand(args) ||
		// A completion writes no file (sr_completion.go).
		(len(args) > 0 && args[0] == completeCommand) ||
		(len(args) > 0 && (args[0] == "serve" || args[0] == "supervise" || args[0] == "standby" || args[0] == "relay")) ||
		// The drain verbs run as root on the box (`sudo subrouter drain`), where
		// the CLI log would create /root/.subrouter for one HTTP request.
		(len(args) > 0 && (args[0] == "drain" || args[0] == "resume" || args[0] == "drain-status"))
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

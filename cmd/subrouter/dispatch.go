package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// run is also how internal/edge starts the program in its lab.
func run(args []string) error {
	return runForProgram("subrouter", args)
}

func runForProgram(program string, args []string) error {
	if err := leaveCodexSharedHome(); err != nil {
		return err
	}
	// The account grammar's one fold, before the `codex` case below: that case
	// is the Codex launcher, which would run `codex add` as a prompt. `sr codex
	// login|logout` are deliberately NOT folded: they reach the real Codex CLI
	// against ~/.codex -- the human's own login under upstream's isolated-Codex
	// model, never a pooled account (owner decision 1).
	args, err := foldAccountGrammar(program, args)
	if err != nil {
		return err
	}
	args = onlyExplain(args)
	if len(args) == 0 {
		if program == "sr" {
			return srForProgram(program, nil)
		}
		usage(program)
		return nil
	}
	if handled, err := runHiddenSessionCommand(program, args); handled {
		return err
	}
	if isVersionCommand(args[0]) {
		printVersion(versionOut, program)
		return nil
	}
	// Upstream's `update` / `rollback` verbs and the once-a-day background
	// `update --auto` (maybeStartAutoUpdate, #381 and #623) are not taken
	// (PATCHES 23, 29): each replaces the binary outside this fork's deploy
	// scripts.

	// A spelling the 2026-09 grammar pass retired prints one line naming its
	// replacement. Here, not only in srRunner.run, because several of them
	// (`shove`, `rename`, `anthropic add`, `chatgpt login`) never reach it.
	if err := retiredSpellingError(program, args); err != nil {
		return err
	}
	// PATCHES §47: in a shell whose macOS login session has ended, refuse
	// every verb the allow list does not name before anything below runs --
	// before the store is even resolved, so no credential, network or launchd
	// step runs first. Not before everything: main has opened the CLI log
	// file, and `cx`, which reaches srRunner.run's copy of this gate through
	// srForProgram, has resolved the Codex store by then (storepath.CodexDir,
	// which may migrate a legacy Codex dir). The verbs handed to srRunner.run
	// are judged by its list here, and again there for `cx`, which reaches it
	// without passing here.
	allowed := func(args []string) bool { return mainVerbAllowedInEndedSession(program, args) }
	if err := refuseInUnusableLoginSession(program, args, allowed); err != nil {
		return err
	}
	// The isolation verbs (`codex isolation-check|migrate-isolation|
	// enroll-isolated|attest-legacy`) are account commands, and the launcher
	// would otherwise hand them to the real Codex CLI as a prompt.
	if isCodexAccountCommand(args) {
		return srForProgram(program, args)
	}
	if program == "sr" &&
		(isDirectSRCommand(args[0]) || strings.Contains(args[0], "@")) {
		return srForProgram(program, args)
	}

	switch args[0] {
	case "naked", "direct":
		return naked(args[1:])
	case "serve":
		return serve(args[1:])
	case "supervise":
		return supervise(args[1:])
	case "standby":
		return standbyCommand(args[1:])
	case "relay":
		return relayCommand(args[1:])
	case "probe":
		return probe(args[1:])
	case "accounts":
		return listAccounts()
	case "transcripts":
		return runTranscriptsCommand(args[1:])
	case "codex":
		return codexLauncher(program, args)
	case "cx":
		return cxAlias(args[1:])
	case "install-daemon":
		return installDaemon(args[1:])
	case "install-systemd":
		return installSystemd(args[1:])
	case "install-launchd":
		return installLaunchd(args[1:])
	case "fingerprint":
		return fingerprintCommand(args[1:])
	case "drain", "resume", "drain-status":
		return drainCommand(args[0], args[1:], os.Stdout, os.Stderr)
	case "token":
		return tokenCommand(args[1:], os.Stdout, os.Stderr, time.Now)
	case "completion":
		return completionCommand(program, args[1:], os.Stdout)
	case "help", "-h", "--help":
		usage(program)
		return nil
	default:
		if isDirectSRCommand(args[0]) || strings.Contains(args[0], "@") {
			return srForProgram(program, args)
		}
		unknown := fmt.Sprintf("unknown command %q", args[0])
		if refusal := refusalNear(unknown, args[0], program+" ", programCommandWords()); refusal != nil {
			return refusal
		}
		return errors.New(unknown)
	}
}

// directSRCommands is every top-level verb srRunner.run dispatches. A verb
// missing here is dead under `sr` and `subrouter` (it reaches only `cx`), which
// is how `sr export` stayed unreachable for its whole life. main_test.go pins
// the exact set.
var directSRCommands = map[string]struct{}{
	"add":              {},
	"addr":             {},
	"add-admin-key":    {},
	"add-api-key":      {},
	"add-key":          {},
	"admin-keys":       {},
	"account":          {},
	"agent":            {},
	"accounts":         {},
	"attach-project":   {},
	"breadcrumbs":      {},
	"claude":           {},
	"claude-aws":       {},
	"claude-direct":    {},
	"cleanup":          {},
	"config":           {},
	"cost":             {},
	"daemon":           {},
	"doctor":           {},
	"error":            {},
	"errors":           {},
	"key-credit":       {},
	"key-credits":      {},
	"g":                {},
	"az":               {},
	"azure":            {},
	"oai":              {},
	"openai":           {},
	"gui":              {},
	"gui-switch":       {},
	"gui-use":          {},
	"import":           {},
	"kimi":             {},
	"list":             {},
	"list-admin-keys":  {},
	"login":            {},
	"ls":               {},
	"logout":           {},
	"peer":             {},
	"peers":            {},
	"pick":             {},
	"plot":             {},
	"qwen":             {},
	"recover":          {},
	"remove":           {},
	"remove-admin-key": {},
	"remote":           {},
	"remotes":          {},
	"reset":            {},
	"rm":               {},
	"server":           {},
	"servers":          {},
	"sessions":         {},
	"setup":            {},
	"spend":            {},
	"status":           {},
	"storage":          {},
	"switch":           {},
	"tenant":           {},
	"tenants":          {},
	"team":             {},
	"trace":            {},
	"whoami":           {},
	"usage":            {},
	"use":              {},
	"why":              {},
}

func isDirectSRCommand(command string) bool {
	_, ok := directSRCommands[command]
	return ok
}

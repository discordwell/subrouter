package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/discordwell/subrouter/internal/broker"
)

// The gate in front of every command when this process cannot use macOS login services (login_session.go). A row of the table says
// with loggedOut that its command may run all the same, and every other is refused. So a new one is refused until somebody thought
// about it, which costs one confusing refusal. The opposite costs a half-finished move, a switch made blind, or a daemon that is
// stopped and cannot be started again: these are what the gate is for.
//
// A command may have the mark when all it does is to print, or to hand the work to a daemon over loopback or a box's pinned TLS.
// It may not when it starts an agent (that can start the daemon through launchd, and reads each login's Keychain item), when it
// writes credentials, the store, a plist or launchd, or when what it prints would be a failure of the Keychain or of TLS dressed as
// the state of an account, as with sr claude list and sr usage.

// refuseInUnusableLoginSession refuses a command when this process cannot use macOS login services. It costs one lookup of the
// user's ID in a session that works.
func refuseInUnusableLoginSession(program, words string) error {
	state := probeLoginSession()
	if state.usable {
		return nil
	}
	return &loginSessionRefusal{program: program, verb: words, state: state, statusElsewhere: statusAsksElsewhere()}
}

// statusAsksElsewhere says why `sr status` would not read this machine's
// daemon here, or "" when it would. srRunner.run hands `status` to cloudStatus
// on team or hosted credential storage, before the daemon view is ever
// reached, so there the refusal must not send the user to it. A file read
// (cloud.json): nothing here needs the login services.
func statusAsksElsewhere() string {
	config, err := cloudModeConfig()
	if err != nil {
		return fmt.Sprintf("it cannot load this machine's credential storage setting (%v)", err)
	}
	switch source := config.EffectiveCredentialSource(); source {
	case broker.CredentialSourceTeam, broker.CredentialSourceHosted:
		return fmt.Sprintf("this machine's credential storage is %s, which it asks instead of the daemon", source)
	}
	return ""
}

// loginSessionRefusal is a verb refused by the gate. main exits 2 on it, and
// prints it without its own "subrouter:" prefix: the message names the
// command itself.
type loginSessionRefusal struct {
	program string
	verb    string
	state   loginSessionState
	// statusElsewhere is statusAsksElsewhere's answer when the verb was
	// refused: why `status` would not read the daemon here, or "".
	statusElsewhere string
}

func (e *loginSessionRefusal) Error() string {
	program := e.program
	if strings.TrimSpace(program) == "" {
		program = "subrouter"
	}
	daemon := fmt.Sprintf("The subrouter daemon is not affected (%s); `%s status` still works here (it reads the daemon).",
		e.state.daemonWhere(), program)
	if e.statusElsewhere != "" {
		daemon = fmt.Sprintf("The subrouter daemon is not affected (%s), but `%s status` does not read it here: %s. "+
			"`%[2]s plot` does.", e.state.daemonWhere(), program, e.statusElsewhere)
	}
	return joinSentences(
		fmt.Sprintf("%s %s: refused: %s.", program, e.verb, e.state.situation()),
		e.state.hostClause(),
		e.state.cannotClause(program, e.verb),
		daemon,
		e.state.remedy(),
	)
}

// commandExit prints a failed command's error the way main always has and
// returns the exit status: 2 for a verb the login-session gate refused and for
// one that is gone, which a script can tell from a verb that ran and failed (1).
func commandExit(w io.Writer, prefix string, err error) int {
	var refusal *loginSessionRefusal
	var gone goneWordError
	if errors.As(err, &refusal) || errors.As(err, &gone) {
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

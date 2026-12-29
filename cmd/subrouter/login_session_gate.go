package main

import (
	"fmt"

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

// refuseInUnusableLoginSession is the refusal of a command in a shell without login services, and nil in any other.
func refuseInUnusableLoginSession(program, words string) error {
	trouble := loginSessionTrouble()
	if trouble == "" {
		return nil
	}
	daemon := "The daemon is not affected."
	// With team or hosted storage `sr status` asks cmux.com over TLS instead.
	if stored, err := cloudModeConfig(); err == nil {
		if source := stored.EffectiveCredentialSource(); source != broker.CredentialSourceTeam && source != broker.CredentialSourceHosted {
			daemon = fmt.Sprintf("The daemon is not affected: `%s status` asks it and works here.", program)
		}
	}
	return refusedCommand(fmt.Sprintf("%s %s: refused, since it could stop half-way: %s %s", program, words, trouble, daemon))
}

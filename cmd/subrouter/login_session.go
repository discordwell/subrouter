package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A shell can belong to a macOS login session that has ended: a tmux or screen
// server and the terminal daemon of some apps outlive a logout, and all their
// shells stay in it. The user lookup fails there, and with it the Keychain, TLS
// by the system's roots and launchd. A command that needs one of them can stop
// half-way: a move sent a login to a box and could not delete the copy here,
// which ends the account at its next renewal (2026-09-30). So sr asks once, and
// refuses every command but those that print or ask the daemon, which is a job
// of the current login and works on (login_session_gate.go).

// loginSessionTrouble is what keeps this process from the login services and
// how to get a shell that has them, or "" where they work. A variable, so that a
// test from such a shell can run the commands.
var loginSessionTrouble = sync.OnceValue(func() string {
	return explainLoginSession(runtime.GOOS, lookupCurrentUID, launchctlManagerName, os.Getenv)
})

// explainLoginSession goes by one question, whether the user of this process's
// own ID is known, which is what the store of logins asks before each use of the
// Keychain. launchctl only says why it is not. There must be no way round the
// lookup, such as $USER or certificates from files: one symptom would go, and
// the store would then read every Keychain item as absent.
func explainLoginSession(goos string, lookup func() (*user.User, error), managerName func() (string, int, error), getenv func(string) string) string {
	if goos != "darwin" {
		return ""
	}
	_, err := lookup()
	var unknown user.UnknownUserIdError
	if !errors.As(err, &unknown) {
		return ""
	}
	name, code, runErr := managerName()
	if runErr != nil || code == 0 {
		return fmt.Sprintf("this process cannot reach macOS login services and so has no Keychain (%v; `launchctl managername` answers %v). "+
			"Run sr from a normal terminal window, outside any sandbox.", err, cmp.Or[any](runErr, name))
	}
	return fmt.Sprintf("this shell belongs to a macOS login session that has ended (%v; `launchctl managername` exits %d), and has no Keychain, TLS or launchd. %s",
		err, code, endedSessionRemedy(getenv))
}

// lookupCurrentUID is not user.Current, which keeps its first answer.
func lookupCurrentUID() (*user.User, error) {
	return user.LookupId(strconv.Itoa(os.Getuid()))
}

// endedSessionRemedy is how to get a shell that works. The innermost host is the
// one that outlived the login: a tmux server that was started in an app's tab
// stays where it is whatever happens to the app. Agents read this too, so it
// asks nobody to signal a process: that would end every terminal of the app.
func endedSessionRemedy(getenv func(string) string) string {
	const window = "Open a new window of a terminal app, such as Terminal.app"
	switch {
	case getenv("TMUX") != "":
		return window + ", and start a new tmux server there (`tmux -L <name>`): plain `tmux` joins the old one."
	case getenv("STY") != "":
		return window + ", and start a new screen session there (`screen`, not `screen -r`)."
	case getenv("PARADEV_TERMINAL_ID") != "" || getenv("SUPERSET_TERMINAL_ID") != "":
		return window + " and not a tab of Paradev, whose tabs share the ended session until a person restarts its terminal daemon " +
			"(Paradev > Settings > Terminal > Terminal daemon > Restart daemon). That closes every Paradev terminal. Do not signal the daemon process."
	}
	return window + "."
}

// launchctlManagerName runs `launchctl managername`: its output, its exit status
// and, where it did not run to one, why. A variable, so that no test runs
// launchctl; requireAquaLaunchd asks it too.
var launchctlManagerName = func() (string, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var output bytes.Buffer
	cmd := exec.CommandContext(ctx, "/bin/launchctl", "managername")
	cmd.Stdout, cmd.Stderr = &output, &output
	err := cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return "", -1, errors.New("no answer within 2s")
	case errors.As(err, &exitErr) && exitErr.Exited():
		return strings.TrimSpace(output.String()), exitErr.ExitCode(), nil
	}
	return strings.TrimSpace(output.String()), 0, err
}

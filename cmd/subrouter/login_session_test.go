package main

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// PATCHES §47. Every test in this package runs in a usable login session, and
// none runs launchctl: this was written from a shell whose session had ended,
// and with the real probe there every test of a gated verb refused, and the
// launchd tests asked the real launchd. A test that wants the ended session
// says so (endedLoginSession), and its daemon read must be its own fake.
func init() {
	probeLoginSession = usableLoginSession
	launchctlManagerName = aquaLaunchd
}

func usableLoginSession() loginSessionState { return loginSessionState{usable: true} }

func aquaLaunchd() (string, int, error) { return "Aqua", 0, nil }

// endedSupersetSession is what the probe returned in the shell this was
// written from.
func endedSupersetSession() loginSessionState {
	return loginSessionState{
		ended:    true,
		reason:   "user: unknown userid 502; `launchctl managername` exits 153: Could not get manager name.",
		host:     "Superset's terminal daemon (running since Sep 30 02:31)",
		hostKind: hostSuperset,
	}
}

// endedLoginSession ends this test's login session.
func endedLoginSession(t *testing.T, state loginSessionState) {
	t.Helper()
	previous := probeLoginSession
	probeLoginSession = func() loginSessionState { return state }
	t.Cleanup(func() { probeLoginSession = previous })
}

// The probe decides on the uid lookup alone and asks launchctl only to explain a
// failed one; everything but darwin is usable (PATCHES §47).
func TestLoginSessionProbe(t *testing.T) {
	unknown, dead := user.UnknownUserIdError(502), func() (string, int, error) { return "Could not get manager name.", 153, nil }
	superset := map[string]string{"SUPERSET_TERMINAL_ID": "b980", "SUPERSET_ORGANIZATION_ID": "org"}
	for _, tc := range []struct {
		name    string
		goos    string
		lookup  error
		manager func() (string, int, error)
		env     map[string]string
		want    loginSessionState // but for its reason
	}{
		{"linux", "linux", unknown, dead, nil, loginSessionState{usable: true}},
		{"the lookup answers", "darwin", nil, dead, nil, loginSessionState{usable: true}},
		{"the lookup fails some other way", "darwin", errors.New("getpwuid_r: EIO"), dead, nil, loginSessionState{usable: true}},
		{"ended", "darwin", unknown, dead, nil, loginSessionState{ended: true}},
		{"not ended: launchd answers", "darwin", unknown, aquaLaunchd, superset, loginSessionState{hostKind: hostSuperset, host: "Superset's terminal daemon"}},
		{"ended, under Superset", "darwin", unknown, dead, superset, loginSessionState{ended: true, hostKind: hostSuperset, host: "Superset's terminal daemon"}},
		// The innermost host is the one that outlived the login.
		{"tmux inside Superset", "darwin", unknown, dead, map[string]string{"TMUX": "/tmp/tmux-502/default,1,0", "SUPERSET_TERMINAL_ID": "b980"},
			loginSessionState{ended: true, hostKind: hostTmux, host: "a tmux server"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := loginSessionProbe{
				goos: tc.goos, lookupUID: func() (*user.User, error) { return nil, tc.lookup }, managerName: tc.manager,
				getenv:   func(key string) string { return tc.env[key] },
				readFile: func(string) ([]byte, error) { return []byte(`{"pid":54677,"startedAt":1790753492725}`), nil },
			}.check()
			checkRemedy(t, got)
			got.reason = ""
			got.host, _, _ = strings.Cut(got.host, " (running since ")
			if got != tc.want {
				t.Fatalf("state %+v, want %+v", got, tc.want)
			}
		})
	}
}

// Every other test drives the probe with stubs. Without this one a wiring that
// never looks (goos fixed to "linux", a lookup that answers nil) would pass the
// whole suite while the gate never fired.
func TestTheProductionProbeAsksThisProcess(t *testing.T) {
	probe := defaultLoginSessionProbe()
	want, wantErr := user.LookupId(strconv.Itoa(os.Getuid()))
	got, err := probe.lookupUID()
	if probe.goos != runtime.GOOS || fmt.Sprintf("%T %v", err, err) != fmt.Sprintf("%T %v", wantErr, wantErr) || (got == nil) != (want == nil) || got != nil && got.Uid != want.Uid {
		t.Fatalf("on %s the probe checks %s, and user %d is %+v (%v), want %+v (%v)", runtime.GOOS, probe.goos, os.Getuid(), got, err, want, wantErr)
	}
}

// checkRemedy holds every remedy to the case it prints in. Superset's "Restart
// daemon" closes every terminal, so it is named only where one ended session
// belongs to Superset, and a pid never: an agent could turn one into a kill.
func checkRemedy(t *testing.T, state loginSessionState) {
	t.Helper()
	said := state.remedy() + state.host
	if button := state.ended && state.hostKind == hostSuperset; strings.Contains(said, "Restart daemon") != button {
		t.Errorf("remedy %q: names Superset's button = %v, want %v", said, !button, button)
	}
	if strings.Contains(said, "54677") {
		t.Errorf("the pid of the daemon is said: %q", said)
	}
}

// From a shell whose login session has ended launchctl refuses (managername
// 153, print 141), and from an ssh session it answers "Background": there a
// bootout of the gui/<uid> agent works and the bootstrap after it is refused,
// which leaves the daemon down with nothing in that shell able to start it
// again. Every launchd path in gui/<uid> asks managername first and runs
// nothing unless it answers Aqua (PATCHES §47).
func TestLaunchdIsNeverAskedOutsideTheGUILogin(t *testing.T) {
	answers := []struct {
		name   string
		answer func() (string, int, error)
		says   string
	}{
		{"ended login session", func() (string, int, error) { return "Could not get manager name.", 153, nil }, "exits 153"},
		{"ssh session", func() (string, int, error) { return "Background", 0, nil }, `"Background"`},
		{"launchctl did not run", func() (string, int, error) { return "", -1, errors.New("no answer within 2s") }, "did not run"},
	}
	actions := []struct {
		name string
		run  func(c launchdController) error
	}{
		{"start", launchdController.start},
		{"stop", launchdController.stop},
		{"restart", launchdController.restart},
		{"remove", launchdController.remove},
		{"restartLaunchAgent", func(c launchdController) error { return restartLaunchAgent(c.home, c.plist(), c.label, c.runner) }},
	}
	// In the GUI login a restart announces its stop to the watchdog, so the
	// job is a scratch one (ops/PATCHES.md §81).
	label := "test.subrouter.login-session"
	for _, answer := range answers {
		for _, action := range actions {
			t.Run(answer.name+"/"+action.name, func(t *testing.T) {
				previous := launchctlManagerName
				launchctlManagerName = answer.answer
				t.Cleanup(func() { launchctlManagerName = previous })
				runner := &recordingRunner{}
				controller := launchdController{label: label, home: t.TempDir(), runner: runner}
				writeLaunchAgentPlist(t, controller)
				err := action.run(controller)
				if err == nil {
					t.Fatalf("%s from a %s went ahead (launchctl calls: %v)", action.name, answer.name, runner.calls)
				}
				if len(runner.calls) != 0 {
					t.Fatalf("%s from a %s ran launchctl anyway: %v", action.name, answer.name, runner.calls)
				}
				if !strings.Contains(err.Error(), answer.says) || !strings.Contains(err.Error(), "launchd was not asked to do anything") {
					t.Fatalf("%s from a %s: %v, want it to say %q and that nothing was run", action.name, answer.name, err, answer.says)
				}
				if answer.name == "ended login session" && (strings.Contains(err.Error(), "opened since your last login") ||
					!strings.Contains(err.Error(), "open a new Terminal.app (or other non-Superset terminal app) window")) {
					t.Fatalf("%s from an ended login session sends the user to a terminal that may share it: %v", action.name, err)
				}
				if _, statErr := os.Stat(controller.plist()); statErr != nil {
					t.Fatalf("%s from a %s removed the plist: %v", action.name, answer.name, statErr)
				}
			})
		}
	}
	// Calibration: in the GUI login every action reaches launchctl, so the
	// zero calls above are the preflight and not a runner that records nothing.
	for _, action := range actions {
		runner := &recordingRunner{}
		controller := launchdController{label: label, home: t.TempDir(), runner: runner}
		writeLaunchAgentPlist(t, controller)
		_ = action.run(controller)
		if !runner.sawContaining("launchctl ") {
			t.Fatalf("%s in the GUI login ran no launchctl (%v); the refusals above prove nothing", action.name, runner.calls)
		}
	}
}

func writeLaunchAgentPlist(t *testing.T, controller launchdController) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(controller.plist()), 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, controller.plist(), "<plist/>\n")
}

// install-daemon that will start the agent asks managername before it writes
// the binary or the plist: an install that wrote both and could not load them
// would leave the old daemon serving beside a plist that says otherwise.
func TestInstallDaemonWritesNothingWhenItCouldNotStartTheAgent(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no launchctl, whatever happens below
	previous := launchctlManagerName
	launchctlManagerName = func() (string, int, error) { return "Could not get manager name.", 153, nil }
	t.Cleanup(func() { launchctlManagerName = previous })

	home := t.TempDir()
	config := testDaemonConfig(home)
	config.Start = true
	plist := launchAgentPath(home, config.Label)
	err := installDaemonWithConfig(config, home, commandRunner{})
	if err == nil || !strings.Contains(err.Error(), "launchd was not asked to do anything") {
		t.Fatalf("install-daemon from an ended login session: %v, want the launchd refusal", err)
	}
	for _, path := range []string{config.InstallPath, plist, config.SRAliasPath} {
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Errorf("install-daemon wrote %s before it knew it could start the agent (stat err %v)", path, statErr)
		}
	}
	// Calibration: the same install that will not start the agent writes
	// them, so the absence above is the preflight.
	config.Start = false
	if err := installDaemonWithConfig(config, home, commandRunner{}); err != nil {
		t.Fatalf("install-daemon without start: %v", err)
	}
	if _, statErr := os.Stat(plist); statErr != nil {
		t.Fatalf("install-daemon without start wrote no plist (%v); the check above proves nothing", statErr)
	}
}

// `install-daemon --dry-run` prints the plist and asks launchd nothing, so the
// preflight is not its business: it runs on Linux, where there is no
// launchctl, and from ssh. --start stays at its default (true) here, as it
// does on the command line.
func TestInstallDaemonDryRunAsksLaunchdNothing(t *testing.T) {
	sandboxHostConfig(t)
	t.Setenv("PATH", t.TempDir())
	for _, answer := range []struct {
		name   string
		answer func() (string, int, error)
	}{
		{"no launchctl (Linux)", func() (string, int, error) { return "", -1, errors.New(`exec: "/bin/launchctl": file does not exist`) }},
		{"ssh session", func() (string, int, error) { return "Background", 0, nil }},
		{"ended login session", func() (string, int, error) { return "Could not get manager name.", 153, nil }},
	} {
		t.Run(answer.name, func(t *testing.T) {
			asked := 0
			previous := launchctlManagerName
			launchctlManagerName = func() (string, int, error) { asked++; return answer.answer() }
			t.Cleanup(func() { launchctlManagerName = previous })
			stdout, err := captureStdout(t, func() error { return installDaemon([]string{"--dry-run"}) })
			if err != nil {
				t.Fatalf("install-daemon --dry-run (%s): %v", answer.name, err)
			}
			if !strings.Contains(stdout, "<plist") {
				t.Fatalf("install-daemon --dry-run printed no plist:\n%s", stdout)
			}
			if asked != 0 {
				t.Fatalf("install-daemon --dry-run asked launchctl managername %d times", asked)
			}
		})
	}
}

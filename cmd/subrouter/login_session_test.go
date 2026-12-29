package main

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Every test of this package runs in a login session that works, and none runs
// launchctl, whatever shell it was started from. One that wants an ended session
// says so.
func init() {
	loginSessionTrouble = func() string { return "" }
	launchctlManagerName = aquaLaunchd
}

func aquaLaunchd() (string, int, error) { return "Aqua", 0, nil }

func endedLaunchd() (string, int, error) { return "Could not get manager name.", 153, nil }

// endLoginSession ends this test's login session.
func endLoginSession(t *testing.T) {
	t.Helper()
	previous := loginSessionTrouble
	loginSessionTrouble = func() string { return "this shell belongs to a macOS login session that has ended." }
	t.Cleanup(func() { loginSessionTrouble = previous })
}

// Only an unknown own user on a Mac counts, and what is said is true where it is
// said: the way out differs by what kept the shell alive, and nobody is asked to
// end a process, since an agent would do it and end every terminal of the app.
func TestWhatIsSaidOfALoginSession(t *testing.T) {
	unknown := user.UnknownUserIdError(502)
	app := map[string]string{"SUPERSET_TERMINAL_ID": "b980"}
	inTmux := map[string]string{"TMUX": "/tmp/tmux-502/default,1,0", "SUPERSET_TERMINAL_ID": "b980"}
	for _, tc := range []struct {
		name, goos string
		lookup     error
		launchd    func() (string, int, error)
		env        map[string]string
		says, not  string // "" says nothing at all
	}{
		{"linux", "linux", unknown, endedLaunchd, nil, "", ""},
		{"the user is known", "darwin", nil, endedLaunchd, nil, "", ""},
		{"the lookup fails some other way", "darwin", errors.New("getpwuid_r: EIO"), endedLaunchd, nil, "", ""},
		{"ended", "darwin", unknown, endedLaunchd, nil, "has ended", "Restart daemon"},
		{"launchd answers", "darwin", unknown, aquaLaunchd, app, "outside any sandbox", "ended"},
		{"ended, in an app's tab", "darwin", unknown, endedLaunchd, app, "Restart daemon", "tmux"},
		{"ended, in tmux in an app's tab", "darwin", unknown, endedLaunchd, inTmux, "tmux -L", "Restart daemon"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := explainLoginSession(tc.goos, func() (*user.User, error) { return nil, tc.lookup }, tc.launchd, func(key string) string { return tc.env[key] })
			if (got == "") != (tc.says == "") || !strings.Contains(got, tc.says) || tc.not != "" && strings.Contains(got, tc.not) || strings.Contains(got, "kill") {
				t.Fatalf("it says %q, want %q and not %q", got, tc.says, tc.not)
			}
		})
	}
	// The one part that no stub above shows: whom the program asks about.
	if got, err := lookupCurrentUID(); err == nil && got.Uid != strconv.Itoa(os.Getuid()) {
		t.Fatalf("the program asks about user %s and is %d", got.Uid, os.Getuid())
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
		{"ended login session", endedLaunchd, "exits 153"},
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
	launchctlManagerName = endedLaunchd
	t.Cleanup(func() { launchctlManagerName = previous })

	// --dry-run only prints, there too and on Linux, where there is no launchctl.
	home := sandboxHostConfig(t)
	if printed, err := captureStdout(t, func() error { return installDaemon([]string{"--dry-run"}) }); err != nil || !strings.Contains(printed, "<plist") {
		t.Fatalf("install-daemon --dry-run: %v\n%s", err, printed)
	}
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

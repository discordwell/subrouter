package main

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/storepath"
)

// Windows persistence uses a per-user Scheduled Task rather than a Windows
// Service. A service runs before and independently of login and needs
// administrator rights to install, which is wrong for a daemon whose whole
// purpose is holding one user's credentials on 127.0.0.1. A Startup-folder or
// Run-key entry needs no elevation either but cannot restart after a crash and
// has no queryable state. A logon-triggered task needs no administrator, starts
// at sign-in, restarts on failure, and answers /Query.
// defaultWindowsTaskName is the task's path in the Task Scheduler.
const defaultWindowsTaskName = `\Subrouter\Daemon`

// windowsTask is a person's daemon on Windows. All of it lies under LOCALAPPDATA, which no domain takes along to another machine.
type windowsTask struct {
	folder string
	bin    string // where this install puts the program, "" for the usual place
	runner taskRunner
}

func (s *windowsTask) describe() string { return "scheduled task " + defaultWindowsTaskName }
func (s *windowsTask) program() string {
	return cmp.Or(s.bin, filepath.Join(s.folder, "bin", "subrouter.exe"))
}
func (s *windowsTask) places() oldPlaces { return oldPlaces{stateDir: storepath.StateDir()} }
func (s *windowsTask) refusal() error    { return nil }

// files is the definition of the task. The address is this machine's own whatever happens: the daemon holds a person's logins.
func (s *windowsTask) files() ([]serviceFile, error) {
	settings, _, _, err := config.Load(storepath.StateDir())
	if err != nil {
		return nil, err
	}
	if bindAddrRequiresAdminToken(settings.Listen) {
		return nil, fmt.Errorf("daemon address %q must be loopback-only", settings.Listen)
	}
	definition := strings.NewReplacer("{{.Exe}}", xmlEscape(s.program()), "{{.Arguments}}", xmlEscape("serve --addr "+settings.Listen+" --sr-switch-interval 10m"), "{{.WorkingDirectory}}", xmlEscape(s.folder)).Replace(windowsTaskTemplate)
	return []serviceFile{{path: filepath.Join(s.folder, "tasks", "daemon.xml"), body: string(encodeUTF16LEWithBOM(definition)), mode: 0o600}}, nil
}

// prepare ends the daemon, since Windows lets nobody replace a program that runs, and keeps others out of the folder with the logins.
func (s *windowsTask) prepare() error {
	_ = s.stop()
	if err := os.MkdirAll(storepath.StateDir(), 0o700); err != nil {
		return err
	}
	return secureWindowsCredentialDir(storepath.StateDir(), os.Getenv("USERNAME"), s.runner)
}

func (s *windowsTask) load() error {
	if err := s.runner.Run("schtasks", "/Create", "/TN", defaultWindowsTaskName, "/XML", filepath.Join(s.folder, "tasks", "daemon.xml"), "/F"); err != nil {
		return err
	}
	return s.start()
}

func (s *windowsTask) installed() bool {
	return s.runner.Run("schtasks", "/Query", "/TN", defaultWindowsTaskName) == nil
}

func (s *windowsTask) start() error {
	return s.runner.Run("schtasks", "/Run", "/TN", defaultWindowsTaskName)
}

// stop ends the daemon that runs. The task stays, and the next logon starts it again.
func (s *windowsTask) stop() error {
	return s.runner.Run("schtasks", "/End", "/TN", defaultWindowsTaskName)
}

func (s *windowsTask) restart() error {
	_ = s.stop() // which fails where it did not run
	return s.start()
}

func (s *windowsTask) remove() error {
	_ = s.stop()
	return s.runner.Run("schtasks", "/Delete", "/TN", defaultWindowsTaskName, "/F")
}

func (s *windowsTask) logs(context.Context) *exec.Cmd { return nil }

const windowsTaskTemplate = `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.4" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Author>Subrouter</Author>
    <Description>Subrouter local daemon (loopback only)</Description>
  </RegistrationInfo>
  <Triggers>
    <LogonTrigger>
      <Enabled>true</Enabled>
    </LogonTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author">
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <AllowHardTerminate>true</AllowHardTerminate>
    <StartWhenAvailable>true</StartWhenAvailable>
    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>
    <IdleSettings>
      <StopOnIdleEnd>false</StopOnIdleEnd>
      <RestartOnIdle>false</RestartOnIdle>
    </IdleSettings>
    <AllowStartOnDemand>true</AllowStartOnDemand>
    <Enabled>true</Enabled>
    <Hidden>false</Hidden>
    <RunOnlyIfIdle>false</RunOnlyIfIdle>
    <DisallowStartOnRemoteAppSession>false</DisallowStartOnRemoteAppSession>
    <UseUnifiedSchedulingEngine>true</UseUnifiedSchedulingEngine>
    <WakeToRun>false</WakeToRun>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Priority>7</Priority>
    <RestartOnFailure>
      <Interval>PT1M</Interval>
      <Count>3</Count>
    </RestartOnFailure>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>{{.Exe}}</Command>
      <Arguments>{{.Arguments}}</Arguments>
      <WorkingDirectory>{{.WorkingDirectory}}</WorkingDirectory>
    </Exec>
  </Actions>
</Task>
`

// encodeUTF16LEWithBOM converts the definition for schtasks /XML, which rejects
// UTF-8 input despite the declared encoding.
func encodeUTF16LEWithBOM(value string) []byte {
	out := []byte{0xFF, 0xFE}
	for _, r := range value {
		if r > 0xFFFF {
			r = 0xFFFD
		}
		out = append(out, byte(r), byte(r>>8))
	}
	return out
}

// secureWindowsCredentialDir removes inherited access and grants the current
// user alone full control, the Windows equivalent of the 0700 the POSIX
// installers rely on. Without it a credential directory inherits whatever the
// parent allows.
func secureWindowsCredentialDir(dir, user string, runner taskRunner) error {
	if strings.TrimSpace(dir) == "" {
		return fmt.Errorf("credential directory is required")
	}
	if strings.TrimSpace(user) == "" {
		return fmt.Errorf("cannot lock %s without a user name", dir)
	}
	if err := runner.Run("icacls", dir, "/inheritance:r"); err != nil {
		return fmt.Errorf("remove inherited access on %s: %w", dir, err)
	}
	if err := runner.Run("icacls", dir, "/grant:r", user+":(OI)(CI)F"); err != nil {
		return fmt.Errorf("grant %s sole access to %s: %w", user, dir, err)
	}
	return nil
}

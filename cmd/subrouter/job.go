package main

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/discordwell/subrouter/internal/fsutil"
)

// job is what the manager of a service runs beside it, as the same user or as root for a server's: a command each hour, or one that is
// started again whenever it ends.
type job struct {
	of     service
	name   string // behind the name of the service
	about  string
	words  []string
	env    map[string]string
	hourly bool
	log    string // a Mac's, where what it says goes. systemd has its journal
}

var errNoManager = errors.New("nothing here starts a command by itself: that takes a daemon under launchd or systemd (sr setup)")

// called is the name by which its manager knows it.
func (j job) called() string {
	switch s := j.of.(type) {
	case *launchd:
		return s.label + "." + j.name
	case *systemd:
		return s.name + "-" + j.name
	}
	return ""
}

func (j job) files() []serviceFile {
	switch s := j.of.(type) {
	case *launchd:
		how := "\t<key>KeepAlive</key>\n\t<true/>\n\t<key>RunAtLoad</key>\n\t<true/>\n\t<key>ThrottleInterval</key>\n\t<integer>15</integer>\n"
		if j.hourly {
			how = "\t<key>ProcessType</key>\n\t<string>Background</string>\n\t<key>StartInterval</key>\n\t<integer>3600</integer>\n"
		}
		env, words := "", ""
		for _, name := range slices.Sorted(maps.Keys(j.env)) {
			env += "\t\t<key>" + xmlEscape(name) + "</key>\n\t\t<string>" + xmlEscape(j.env[name]) + "</string>\n"
		}
		for _, word := range j.words {
			words += "\t\t<string>" + xmlEscape(word) + "</string>\n"
		}
		return []serviceFile{{path: launchAgentPath(s.home, j.called()), mode: 0o644, body: `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>EnvironmentVariables</key>
	<dict>
` + env + `	</dict>
` + how + `	<key>Label</key>
	<string>` + xmlEscape(j.called()) + `</string>
	<key>ProgramArguments</key>
	<array>
` + words + `	</array>
	<key>StandardErrorPath</key>
	<string>` + xmlEscape(j.log) + `</string>
	<key>StandardOutPath</key>
	<string>` + xmlEscape(j.log) + `</string>
</dict>
</plist>
`}}
	case *systemd:
		folder, body := filepath.Dir(s.unit()), "[Unit]\nDescription="+j.about+"\nStartLimitIntervalSec=0\n\n[Service]\n"
		if s.server != nil {
			body += "User=root\n" // which also says HOME
		}
		for _, name := range slices.Sorted(maps.Keys(j.env)) {
			body += "Environment=" + systemdQuote(name+"="+j.env[name]) + "\n"
		}
		words := make([]string, len(j.words))
		for i, word := range j.words {
			words[i] = strings.ReplaceAll(systemdQuote(word), "$", "$$")
		}
		body += "ExecStart=" + strings.Join(words, " ") + "\n"
		if j.hourly {
			return []serviceFile{{path: filepath.Join(folder, j.called()+".service"), mode: 0o644, body: body + "Type=oneshot\n"},
				{path: filepath.Join(folder, j.called()+".timer"), mode: 0o644, body: "[Unit]\nDescription=" + j.about + "\n\n[Timer]\nOnCalendar=hourly\nRandomizedDelaySec=30min\nPersistent=true\n\n[Install]\nWantedBy=timers.target\n"}}
		}
		return []serviceFile{{path: filepath.Join(folder, j.called()+".service"), mode: 0o644, body: body + "Restart=always\nRestartSec=15\n\n[Install]\nWantedBy=default.target\n"}}
	}
	return nil
}

// unit is the one that systemd is asked for.
func (j job) unit() string {
	if j.hourly {
		return j.called() + ".timer"
	}
	return j.called() + ".service"
}

func (j job) installed() bool {
	files := j.files()
	return len(files) > 0 && exists(files[len(files)-1].path)
}

func (j job) runs() bool {
	switch s := j.of.(type) {
	case *launchd:
		return s.runner.Run("launchctl", "print", s.domain()+"/"+j.called()) == nil
	case *systemd:
		return s.systemctl("is-active", "--quiet", j.unit()) == nil
	}
	return false
}

// says is how a person reads what the job said.
func (j job) says() string {
	s, linux := j.of.(*systemd)
	switch {
	case !linux:
		return "tail " + j.log
	case s.server != nil:
		return "journalctl -u " + j.called()
	}
	return "journalctl --user -u " + j.called()
}

// lastWords is the last line that the job itself said.
func (j job) lastWords() string {
	s, linux := j.of.(*systemd)
	if !linux {
		body, _ := os.ReadFile(j.log)
		return lastLine(string(body))
	}
	words := []string{"-u", j.called(), "-t", filepath.Base(j.words[0]), "-n", "1", "-o", "cat", "--no-pager"}
	if s.server == nil {
		words = append(words, "--user")
	}
	out, _ := exec.Command("journalctl", words...).Output()
	return lastLine(string(out))
}

// start has the manager run the job as it is written here, and leaves one alone that runs so already.
func (j job) start() error {
	files, same := j.files(), true
	if len(files) == 0 {
		return errNoManager
	}
	if s := asServer(j.of); s != nil && os.Geteuid() != 0 {
		return fmt.Errorf("%s: %w", s.describe(), fs.ErrPermission)
	}
	for _, file := range files {
		body, err := os.ReadFile(file.path)
		same = same && err == nil && string(body) == file.body
	}
	if same && j.runs() {
		return nil
	}
	if s, mac := j.of.(*launchd); mac {
		if err := errors.Join(s.refusal(), os.MkdirAll(filepath.Dir(j.log), 0o755)); err != nil {
			return err
		}
	}
	for _, file := range files {
		if err := errors.Join(os.MkdirAll(filepath.Dir(file.path), 0o755), fsutil.WriteFileAtomic(file.path, []byte(file.body), file.mode)); err != nil {
			return err
		}
	}
	switch s := j.of.(type) {
	case *launchd:
		_ = s.runner.Run("launchctl", "bootout", s.domain()+"/"+j.called())
		return s.runner.Run("launchctl", "bootstrap", s.domain(), files[0].path)
	case *systemd:
		return errors.Join(s.systemctl("daemon-reload"), s.systemctl("enable", j.unit()), s.systemctl("restart", j.unit()))
	}
	return nil
}

// stop ends the job and takes its files away. What it is doing just then goes on to its end, where that ignores a signal.
func (j job) stop() error {
	if !j.installed() {
		return nil
	}
	switch s := j.of.(type) {
	case *launchd:
		if err := s.refusal(); err != nil {
			return err
		}
		if j.runs() {
			if err := s.runner.Run("launchctl", "bootout", s.domain()+"/"+j.called()); err != nil {
				return err
			}
		}
	case *systemd:
		if s.server != nil && os.Geteuid() != 0 {
			return fmt.Errorf("%s: %w", s.describe(), fs.ErrPermission)
		}
		if err := s.systemctl("disable", "--now", j.unit()); err != nil {
			return err
		}
	}
	for _, file := range j.files() {
		if err := os.Remove(file.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if s, linux := j.of.(*systemd); linux {
		err := s.systemctl("daemon-reload")
		_ = s.systemctl("reset-failed", j.unit()) // or it stays in the list as a failed one, as an ssh does that was ended
		return err
	}
	return nil
}

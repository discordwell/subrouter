package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/fsutil"
)

const defaultDaemonLabel = "ai.manaflow.subrouter"

// launchd is a person's daemon on a Mac.
type launchd struct {
	label, home string
	words       map[string]string // what serve is told, beside what the plist says already
	runner      taskRunner
	// What this install is told: the program, the folder of its log, the one that it runs in, and its PATH. "" is as before.
	bin, logFolder, folder, path string
}

func launchAgentPath(home, label string) string {
	return filepath.Join(home, "Library", "LaunchAgents", label+".plist")
}

func (s *launchd) plist() string    { return launchAgentPath(s.home, s.label) }
func (s *launchd) program() string  { program, _, _, _ := s.as(); return program }
func (s *launchd) describe() string { return s.label }
func (s *launchd) domain() string   { return fmt.Sprintf("gui/%d", os.Getuid()) }

func (s *launchd) installed() bool {
	_, err := os.Stat(s.plist())
	return err == nil
}

// plistNode is an element of an XML property list. In a dict each key stands before its value.
type plistNode struct {
	XMLName xml.Name
	Text    string      `xml:",chardata"`
	Nodes   []plistNode `xml:",any"`
}

func (n plistNode) value(key string) plistNode {
	for i, node := range n.Nodes {
		if node.XMLName.Local == "key" && node.Text == key && i+1 < len(n.Nodes) {
			return n.Nodes[i+1]
		}
	}
	return plistNode{}
}

// readPlist is what a plist says: the words of its command, and its environment. A missing one says nothing.
func readPlist(path string) (words []string, env map[string]string, err error) {
	env = map[string]string{}
	body, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, env, nil
	} else if err != nil {
		return nil, env, err
	}
	var plist plistNode
	if err = xml.Unmarshal(body, &plist); err == nil && (len(plist.Nodes) != 1 || plist.Nodes[0].XMLName.Local != "dict") {
		err = errors.New("it has no dictionary")
	}
	if err != nil {
		return nil, env, fmt.Errorf("read %s: %w; installing over it would drop what was added to it by hand. Convert it with 'plutil -convert xml1 %s', or move it aside to install a fresh one", path, err, path)
	}
	for _, word := range plist.Nodes[0].value("ProgramArguments").Nodes {
		words = append(words, word.Text)
	}
	variables := plist.Nodes[0].value("EnvironmentVariables").Nodes
	for i := 0; i+1 < len(variables); i += 2 {
		if variables[i].XMLName.Local != "key" || variables[i+1].XMLName.Local != "string" {
			return nil, env, fmt.Errorf("read %s: EnvironmentVariables has something else than names with their text", path)
		}
		env[variables[i].Text] = variables[i+1].Text
	}
	return words, env, nil
}

// as is the program, the folder of its log, the folder that it runs in and its PATH: what this install is told, else what the last one
// was told, by its plist, else the usual.
func (s *launchd) as() (program, logs, folder, path string) {
	var plist plistNode
	if body, err := os.ReadFile(s.plist()); err == nil && xml.Unmarshal(body, &plist) == nil && len(plist.Nodes) == 1 {
		says := plist.Nodes[0]
		words, _, _ := readPlist(s.plist())
		if len(words) > 1 && words[1] == "supervise" && flagsIn(words)["worker-bin"] == words[0] { // as an install writes it
			program, path = words[0], says.value("EnvironmentVariables").value("PATH").Text
			if log := says.value("StandardErrorPath").Text; log != "" {
				logs = filepath.Dir(log)
			}
			if at := says.value("WorkingDirectory").Text; sameFile(at, at) { // launchd starts nothing in a folder that is gone
				folder = at
			}
		}
	}
	program = cmp.Or(s.bin, program, filepath.Join(s.home, "bin", "subrouter"))
	usual := strings.Join([]string{filepath.Dir(program), "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"}, ":")
	return program, cmp.Or(s.logFolder, logs, filepath.Join(s.home, "Library", "Logs")), cmp.Or(s.folder, folder, s.home), cmp.Or(s.path, path, usual)
}

// places are its own, or through a supervisor those of its worker-config.json too.
func (s *launchd) places() oldPlaces {
	words, env, err := readPlist(s.plist())
	was := oldPlaces{env: env, cloudConfig: filepath.Join(s.home, ".config", "subrouter", "cloud.json")}
	if err != nil {
		was.unread = filepath.Base(s.plist())
	}
	if path := flagsIn(words)["worker-config"]; path != "" {
		more, workers, err := resolveWorkerLaunch(supervisorConfig{WorkerConfig: path})
		if err != nil {
			was.unread = filepath.Base(path)
		}
		words = append(words, more...)
		maps.Copy(env, workers)
	}
	was.flags = flagsIn(words)
	if was.words = servesWith(words); slices.Contains(words, "--worker-config") {
		was.words = words // its own words are flags of the supervisor, which serve does not know
	}
	was.cloudConfig = cmp.Or(was.flags["cloud-config"], was.cloudConfig)
	was.stateDir = cmp.Or(env["SUBROUTER_STATE_DIR"], filepath.Join(s.home, ".subrouter"))
	return was
}

// files is the plist. What somebody added to its environment by hand stays (2026-09-28: a second install dropped seven settings, and the
// daemon came back healthy without them). So do the settings that config.json has now, and the address, for the build before.
func (s *launchd) files() ([]serviceFile, error) {
	if _, _, err := readPlist(s.plist()); err != nil {
		return nil, err
	}
	was := s.places()
	words, err := serveWords(s.home, was.words, s.words)
	if err != nil {
		return nil, err
	}
	added, kept := was.env, map[string]string{}
	maps.DeleteFunc(added, func(name, _ string) bool { return name == "HOME" || name == "PATH" })
	if added["SUBROUTER_TRANSCRIPT_AZURE_URL"] != "" && !slices.ContainsFunc(words, func(word string) bool { return strings.HasPrefix(word, "--transcripts") }) {
		return nil, fmt.Errorf("SUBROUTER_TRANSCRIPT_AZURE_URL in %s sends transcripts to Azure, and serve ends at its start without a folder for them. Pass --transcripts, or take that name out", s.plist())
	}
	state := cmp.Or(added["SUBROUTER_STATE_DIR"], filepath.Join(s.home, ".subrouter"))
	program, logs, folder, path := s.as()
	entry := func(name, value string) string {
		return "\t\t<key>" + xmlEscape(name) + "</key>\n\t\t<string>" + xmlEscape(value) + "</string>\n"
	}
	env := entry("HOME", s.home) + entry("PATH", path)
	for _, name := range slices.Sorted(maps.Keys(added)) {
		one := entry(name, added[name])
		env, kept[one] = env+one, name
	}
	command := []string{program, "supervise"}
	if address := was.otherAddress(); address != "" { // which this build's supervisor does not read
		command = append(command, "--addr", address)
	}
	command = append(command, "--control-socket", filepath.Join(state, "supervisor.sock"), "--worker-bin", program, "--")
	line := ""
	for _, word := range append(command, words...) {
		line += "\t\t<string>" + xmlEscape(word) + "</string>\n"
	}
	// launchd cuts whatever a job still does ExitTimeOut seconds after it told it to end, and after five where nobody says.
	return []serviceFile{{path: s.plist(), mode: 0o600, kept: kept, hides: secretsIn(words), body: `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>EnvironmentVariables</key>
	<dict>
` + env + `	</dict>
	<key>ExitTimeOut</key>
	<integer>` + fmt.Sprint(int(launchdEndsIn.Seconds())) + `</integer>
	<key>KeepAlive</key>
	<true/>
	<key>Label</key>
	<string>` + xmlEscape(s.label) + `</string>
	<key>ProgramArguments</key>
	<array>
` + line + `	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>StandardErrorPath</key>
	<string>` + xmlEscape(filepath.Join(logs, "subrouter.err.log")) + `</string>
	<key>StandardOutPath</key>
	<string>` + xmlEscape(filepath.Join(logs, "subrouter.log")) + `</string>
	<key>WorkingDirectory</key>
	<string>` + xmlEscape(folder) + `</string>
</dict>
</plist>
`}}, nil
}

// launchdEndsIn is how long the daemon may take to end its answers when launchd stops it.
const launchdEndsIn = 2 * time.Minute

func xmlEscape(value string) string {
	var out bytes.Buffer
	_ = xml.EscapeText(&out, []byte(value))
	return out.String()
}

func (s *launchd) prepare() error {
	_, logs, _, _ := s.as()
	return os.MkdirAll(logs, 0o755)
}

// refusal is asked before launchd is asked for anything (PATCHES §47): `launchctl managername` has to answer Aqua, the desktop login
// that the job lives in. In a shell whose login has ended launchctl refuses, and from ssh a job can be stopped and not started again.
func (s *launchd) refusal() error {
	name, code, err := launchctlManagerName()
	switch {
	case err != nil:
		return fmt.Errorf("launchd was not asked to do anything: `launchctl managername` did not run (%v), so this shell's launchd session is unknown", err)
	case code != 0:
		return fmt.Errorf("launchd was not asked to do anything: `launchctl managername` exits %d: %s -- this shell belongs to a macOS login session that has ended, "+
			"where a stop could land and the start after it fail. %s", code, name, endedSessionRemedy(os.Getenv))
	case name != "Aqua":
		return fmt.Errorf("launchd was not asked to do anything: this shell's launchd session is %q, not the GUI login (\"Aqua\"), and from here gui/%d can be stopped and not started. "+
			"Run this from a terminal in the logged-in desktop session", name, os.Getuid())
	}
	return nil
}

// start leaves a job alone that runs. Its callers include each launch whose question for the daemon's health was not answered in 1.5 s,
// which a busy daemon misses too, and a kill there once ended every session on the machine. launchctl fails to load a job that is
// loaded, and for real reasons: print tells the two apart.
func (s *launchd) start() error {
	if err := s.refusal(); err != nil {
		return err
	}
	err := s.runner.Run("launchctl", "bootstrap", s.domain(), s.plist())
	if err != nil && s.loaded() {
		return s.runner.Run("launchctl", "kickstart", s.domain()+"/"+s.label) // starts one that is loaded and stands
	}
	return err
}

func (s *launchd) loaded() bool {
	return s.runner.Run("launchctl", "print", s.domain()+"/"+s.label) == nil
}

func (s *launchd) stop() error {
	if err := s.refusal(); err != nil {
		return err
	}
	return s.runner.Run("launchctl", "bootout", s.domain(), s.plist())
}

// restart waits until launchd has let go of the old job, which ends its answers first: a load before that fails, and nobody serves.
func (s *launchd) restart() error {
	if err := s.refusal(); err != nil {
		return err
	}
	// The watchdog (PATCHES §81) loads a job that is gone within 5 s, which would win against the load here. It is told of this gap alone,
	// so a restart that fails is its to mend.
	announceWatchdogStop(s.home, s.label, launchdEndsIn+time.Minute)
	defer withdrawWatchdogStop(s.home, s.label)
	_ = s.runner.Run("launchctl", "bootout", s.domain(), s.plist())
	if !lookUntil(launchdEndsIn+10*time.Second, func() bool { return !s.loaded() }) {
		return errors.New("launchd still holds the old daemon. When it has ended: " + programBase() + " daemon start")
	}
	return s.runner.Run("launchctl", "bootstrap", s.domain(), s.plist())
}

func (s *launchd) load() error { return s.restart() }

func (s *launchd) remove() error {
	if err := s.refusal(); err != nil {
		return err
	}
	_ = s.runner.Run("launchctl", "bootout", s.domain(), s.plist())
	if err := os.Remove(s.plist()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (s *launchd) logs(ctx context.Context) *exec.Cmd {
	_, logs, _, _ := s.as()
	return exec.CommandContext(ctx, "tail", "-n", "100", "-F", filepath.Join(logs, "subrouter.log"), filepath.Join(logs, "subrouter.err.log"))
}

// watchdogStopMarkerHook sees the label of every stop marker announced or
// withdrawn. The tests fail through it on the live job's label.
var watchdogStopMarkerHook = func(label string) {}

// watchdogStopMarker is the file that subrouter-watchdog.sh `hold` writes, always under ~/.subrouter.
func watchdogStopMarker(home, label string) string {
	watchdogStopMarkerHook(label)
	return filepath.Join(home, ".subrouter", "watchdog-stop."+label)
}

// announceWatchdogStop tells the watchdog to leave label unloaded for so long. Without the marker it may load the job early.
func announceWatchdogStop(home, label string, hold time.Duration) {
	path := watchdogStopMarker(home, label)
	if os.MkdirAll(filepath.Dir(path), 0o700) == nil {
		_ = fsutil.WriteFileAtomic(path, fmt.Appendf(nil, "label=%s\nuntil=%d\nby=%s (pid %d)\n", label, time.Now().Add(hold).Unix(), programBase(), os.Getpid()), 0o644)
	}
}

func withdrawWatchdogStop(home, label string) { _ = os.Remove(watchdogStopMarker(home, label)) }

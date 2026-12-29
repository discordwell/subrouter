package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"text/template"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/storepath"
)

const defaultSystemdServiceName = "subrouter"

// systemd is a person's daemon on Linux, or that of a server, which root installs, which has a user of its own, and whose address
// systemd opens before the network is there.
type systemd struct {
	name   string // of its units; a server can have several, one of them with the usual name
	home   string
	state  string
	words  map[string]string // what serve is told, beside what the unit says already
	bin    string            // where a person's program goes, "" for where it is
	server *serverUnit       // nil for a person's
	runner taskRunner
}

// serverUnit is what a server's environment file, /etc/default/subrouter, says beside the unit.
type serverUnit struct {
	User, Group, program                         string
	addr, sessions, transcripts, interval, extra string
	addrGiven                                    bool              // on this command line, and so what config.json shall say
	tokens                                       map[string]string // that this command line gives, each by its name in the environment file
	moves                                        bool              // to another address than the one that systemd has open
	legacy                                       []string          // services from before Subrouter had its name, which make way for this one
}

// systemdEtcDir is /etc, and in a test a folder of its own.
var systemdEtcDir = "/etc"

func systemdDefaultPath(name string) string {
	return filepath.Join(systemdEtcDir, "default", name)
}

func serverUnitPath(name, kind string) string {
	return filepath.Join(systemdEtcDir, "systemd", "system", name+"."+kind)
}

// socketOpens is the addresses that a server's socket has systemd open.
func (s *systemd) socketOpens() (addresses []string) {
	body, _ := os.ReadFile(serverUnitPath(s.name, "socket"))
	for line := range strings.Lines(string(body)) {
		if address, is := strings.CutPrefix(strings.TrimSpace(line), "ListenStream="); is {
			addresses = append(addresses, address)
		}
	}
	return addresses
}

// opens reports that whoever asks at address, a host with its port, comes to this server.
func (s *systemd) opens(address string) bool {
	return slices.ContainsFunc(s.socketOpens(), func(open string) bool { return sameAddress(open, address) })
}

// sameAddress reports two addresses that no two programs can have at once: an unspecified host is every host.
func sameAddress(one, other string) bool {
	host, port, err := net.SplitHostPort(one)
	otherHost, otherPort, otherErr := net.SplitHostPort(other)
	every := func(host string) bool { return host == "" || net.ParseIP(host).IsUnspecified() }
	return err == nil && otherErr == nil && port == otherPort && (host == otherHost || every(host) || every(otherHost))
}

func userSystemdUnitPath(home string) string {
	return filepath.Join(home, ".config", "systemd", "user", defaultSystemdServiceName+".service")
}

// personsSystemd is the service of a person, which nobody has two of.
func personsSystemd(home string) *systemd {
	return &systemd{name: defaultSystemdServiceName, home: home, state: filepath.Join(home, ".subrouter"), runner: commandRunner{}}
}

// serversService is the service for others with that name, as its files describe it: an install that says nothing of its folder, its user
// or its program leaves them as they are. One that is not installed has a state folder of its own name.
func serversService(name string) *systemd {
	s := &systemd{name: name, home: systemdServiceHome, server: &serverUnit{User: "subrouter", program: "/usr/local/bin/subrouter"}, runner: commandRunner{}}
	if name != defaultSystemdServiceName {
		s.home = filepath.Join(filepath.Dir(systemdServiceHome), name)
	}
	s.home = cmp.Or(readDefaultValue(systemdDefaultPath(name), "SUBROUTER_STATE_DIR"), s.home)
	s.state = s.home
	body, _ := os.ReadFile(s.unit())
	for _, line := range unitLines(string(body)) {
		switch key, value, _ := strings.Cut(line.text, "="); key {
		case "User":
			s.server.User = value
		case "Group":
			s.server.Group = value
		case "ExecStart":
			s.server.program = cmp.Or(flagsIn(systemdWords(value))["worker-bin"], s.server.program)
		}
	}
	s.server.Group = cmp.Or(s.server.Group, s.server.User)
	return s
}

// serversServices are those for others on this machine: the one with the usual name, installed or not, and each that has another.
func serversServices() []*systemd {
	all := []*systemd{serversService(defaultSystemdServiceName)}
	units, _ := filepath.Glob(serverUnitPath("*", "service"))
	for _, unit := range units {
		body, _ := os.ReadFile(unit)
		if name := strings.TrimSuffix(filepath.Base(unit), ".service"); name != defaultSystemdServiceName && strings.Contains(string(body), "\n"+serversDescription+"\n") {
			all = append(all, serversService(name))
		}
	}
	return all
}

// serverNamed is the one of that name for whoever takes it away: installed, or gone with its settings still there.
func serverNamed(name string) (*systemd, error) {
	var names []string
	for _, s := range serversServices() {
		if s.installed() && s.name == name {
			return s, nil
		} else if s.installed() {
			names = append(names, s.name)
		}
	}
	if s := serversService(name); systemdName.MatchString(name) && !s.installed() && readDefaultValue(systemdDefaultPath(name), "SUBROUTER_STATE_DIR") != "" {
		return s, nil
	}
	return nil, fmt.Errorf("no Subrouter for others is called %q here. There is: %s", name, cmp.Or(strings.Join(names, ", "), "none"))
}

// serversDescription is how a unit of ours is told from another program's.
const serversDescription = "Description=Subrouter AI agent router"

func (s *systemd) unit() string {
	if s.server != nil {
		return serverUnitPath(s.name, "service")
	}
	return userSystemdUnitPath(s.home)
}

func (s *systemd) program() string {
	if s.server != nil {
		return s.server.program
	}
	return cmp.Or(s.bin, flagsIn(systemdWords(s.says("ExecStart")))["worker-bin"], filepath.Join(s.home, ".local", "bin", "subrouter"))
}

// says is the value of a line of the unit, "" for one that it has not.
func (s *systemd) says(key string) (value string) {
	body, _ := os.ReadFile(s.unit())
	for _, line := range unitLines(string(body)) {
		if its, is := strings.CutPrefix(line.text, key+"="); is {
			value = its
		}
	}
	return value
}

func (s *systemd) describe() string {
	if s.server != nil {
		return s.name + ".service"
	}
	return s.name + ".service (user)"
}

// sr is how somebody types sr for the daemon of a server: as its own user, since it can read what that one writes and nothing of root's.
func (s *systemd) sr() string {
	return fmt.Sprintf(`sudo -H -u %s env "PATH=$PATH" SUBROUTER_STATE_DIR=%s %s`, s.server.User, s.places().stateDir, filepath.Join(filepath.Dir(s.program()), "sr"))
}

func (s *systemd) installed() bool {
	_, err := os.Stat(s.unit())
	return err == nil
}

// systemctl asks the manager that has the unit. A person's is found by a variable that not every shell has, such as one of su.
func (s *systemd) systemctl(words ...string) error {
	if s.server == nil {
		if run := fmt.Sprintf("/run/user/%d", os.Getuid()); os.Getenv("XDG_RUNTIME_DIR") == "" && sameFile(run, run) {
			_ = os.Setenv("XDG_RUNTIME_DIR", run)
		}
		words = append([]string{"--user"}, words...)
	}
	return s.runner.Run("systemctl", words...)
}

func (s *systemd) refusal() error {
	if runtime.GOOS != "linux" {
		return errors.New("systemd runs on Linux alone")
	}
	if s.server != nil {
		if os.Geteuid() != 0 {
			return errors.New("install-systemd must run as root; use sudo")
		}
		return nil
	}
	if found := slices.DeleteFunc([]string{serverUnitPath(s.name, "service"), serverUnitPath(s.name, "socket")}, func(path string) bool { _, err := os.Stat(path); return err != nil }); len(found) > 0 {
		return fmt.Errorf("this machine has a Subrouter for all its users, which would be in the way of your own (%s). To take it away: sudo systemctl disable --now subrouter.service subrouter.socket, and delete these files", strings.Join(found, ", "))
	}
	if err := s.systemctl("show-environment"); err != nil {
		return errors.New("this machine has no systemd for " + cmp.Or(os.Getenv("USER"), "you"))
	}
	return nil
}

// places are what the unit says with what `systemctl edit` put beside it, and the files that it has its environment from.
func (s *systemd) places() oldPlaces {
	was := oldPlaces{env: map[string]string{}, stateDir: s.state}
	read := func(path string) string {
		body, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			was.unread = path
		}
		return string(body)
	}
	specifiers := strings.NewReplacer("%%", "%%", "%h", s.home) // the one that a person has a use for
	added, _ := filepath.Glob(s.unit() + ".d/*.conf")
	var words, files []string
	for i, path := range append([]string{s.unit()}, added...) {
		for _, line := range unitLines(read(path)) {
			switch key, value, _ := strings.Cut(specifiers.Replace(line.text), "="); key {
			case "Environment":
				for _, one := range systemdWords(value) {
					name, value, _ := strings.Cut(one, "=")
					was.env[name] = value
				}
			case "EnvironmentFile":
				files = append(files, strings.TrimPrefix(value, "-"))
			case "ExecStart":
				if words = systemdWords(value); i == 0 { // what stands beside the unit goes on counting there
					was.words = servesWith(words)
				}
			}
		}
	}
	if s.server != nil && !slices.Contains(files, systemdDefaultPath(s.name)) { // an environment file stands without its unit while a server is set up
		files = append(files, systemdDefaultPath(s.name))
	}
	for _, path := range files { // which count more than the unit's own lines
		for line := range strings.Lines(read(path)) {
			if name := systemdEnvironmentKey(line); name != "" {
				was.env[name] = readDefaultValue(path, name)
			}
		}
	}
	if s.server != nil {
		words = append([]string{"--"}, strings.Fields(was.env["SUBROUTER_EXTRA_ARGS"])...)
		maps.Copy(was.env, s.server.tokens)
		if addr := was.env["SUBROUTER_ADDR"]; addr != "" {
			words = append(words, "--addr", addr)
		}
		if sessions := was.env["SUBROUTER_SESSIONS"]; sessions != "" {
			words = append(words, "--sessions", sessions)
		}
		was.words = servesWith(words)
	}
	was.flags = flagsIn(words)
	was.stateDir = cmp.Or(was.env["SUBROUTER_STATE_DIR"], was.stateDir)
	was.cloudConfig = cmp.Or(was.flags["cloud-config"], filepath.Join(s.home, ".config", "subrouter", "cloud.json"))
	return was
}

func (s *systemd) files() ([]serviceFile, error) {
	if s.server != nil {
		return s.serverFiles()
	}
	was := s.places()
	if was.unread != "" {
		return nil, fmt.Errorf("%s cannot be read", was.unread)
	}
	if i := slices.Index(was.words, "--sr-switch-interval"); i >= 0 && i+1 < len(was.words) && was.words[i+1] == "0" {
		was.words = slices.Delete(slices.Clone(was.words), i, i+2) // builds before wrote it for everybody, and then no limit was read again
	}
	words, err := serveWords(s.home, was.words, s.words)
	if err != nil {
		return nil, err
	}
	hides := secretsIn(words)
	for i, word := range words {
		if strings.IndexFunc(word, func(c rune) bool { return c <= ' ' || strings.ContainsRune(`"'\%$;`, c) }) >= 0 {
			words[i] = systemdQuote(word)
		}
	}
	unit, err := s.render(strings.Join(words, " "), was.otherAddress())
	if err != nil {
		return nil, err
	}
	previous, _ := os.ReadFile(s.unit())
	unit, kept := keepUnitLines(unit, string(previous), "StartLimitIntervalSec=60", "StartLimitBurst=5", "BindReadOnlyPaths="+systemdQuote(was.cloudConfig),
		"ReadWritePaths="+systemdQuote(s.state)+" "+systemdQuote(filepath.Join(s.home, ".config", "subrouter"))+" "+systemdQuote("-"+filepath.Join(s.home, ".codex-accounts")))
	return []serviceFile{{path: s.unit(), body: unit, mode: 0o600, kept: kept, hides: hides}}, nil
}

// unitLine is a line of a unit, with the section that it stands in.
type unitLine struct{ section, text string }

// unitLines is what a unit says. A line that goes on behind a backslash is one.
func unitLines(body string) (lines []unitLine) {
	section := "[Unit]"
	for line := range strings.Lines(strings.ReplaceAll(body, "\\\n", " ")) {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "[") {
			section = line
		} else if line != "" {
			lines = append(lines, unitLine{section, line})
		}
	}
	return lines
}

// keepUnitLines is the unit with what somebody added to the one before by hand: a proxy, a limit, another folder. Each such line goes to
// the end of its section, where it counts beside ours or in place of it. gone are the lines that a build before this one wrote: one that
// render writes no more has to stand there, or it is taken for a person's and stays for ever. A setting that config.json has now stays as
// well: the build before finds it here when somebody goes back. A unit that has all of ours already stays as it is, to the byte.
func keepUnitLines(rendered, previous string, gone ...string) (whole string, kept map[string]string) {
	ours, found, asItIs := unitLines(rendered), 0, true
	kept = map[string]string{}
	added := map[string]string{}
	var sections []string
	for _, line := range unitLines(previous) {
		if slices.Contains(ours, line) {
			found++
			continue
		}
		key, value, sets := strings.Cut(line.text, "=")
		if key == "ExecStart" || slices.Contains(gone, line.text) {
			asItIs = false
			continue
		}
		if key == "Environment" {
			words := systemdWords(value)
			stay := slices.DeleteFunc(slices.Clone(words), func(word string) bool { name, _, _ := strings.Cut(word, "="); return name == "HOME" })
			if len(stay) < len(words) {
				if asItIs = false; len(stay) == 0 {
					continue
				}
				line.text = "Environment="
				for _, word := range stay {
					line.text += systemdQuote(word) + " "
				}
				line.text = strings.TrimSpace(line.text)
			}
			for i, word := range stay {
				stay[i], _, _ = strings.Cut(word, "=")
			}
			key = strings.Join(stay, ", ")
		}
		asItIs = asItIs && strings.Contains(previous, "\n"+line.text+"\n")
		if added[line.section] == "" {
			sections = append(sections, line.section)
		}
		added[line.section] += line.text + "\n"
		if sets && !strings.HasPrefix(key, "#") && !strings.HasPrefix(key, ";") {
			kept[line.text+"\n"] = key
		}
	}
	if asItIs && found == len(ours) {
		return previous, kept
	}
	for _, section := range sections {
		if !strings.Contains(rendered, section+"\n") {
			rendered += "\n" + section + "\n"
		}
		end := strings.Index(rendered, section+"\n")
		if next := strings.Index(rendered[end:], "\n\n"); next >= 0 {
			end += next + 1
		} else {
			end = len(rendered)
		}
		rendered = rendered[:end] + added[section] + rendered[end:]
	}
	return rendered, kept
}

func (s *systemd) serverFiles() ([]serviceFile, error) {
	u := s.server
	if _, _, err := net.SplitHostPort(u.addr); err != nil {
		return nil, fmt.Errorf("--addr needs a host and a port: %w", err)
	}
	if _, err := time.ParseDuration(u.interval); err != nil {
		return nil, fmt.Errorf("--sr-switch-interval is a time such as 10m: %w", err)
	}
	for name, value := range map[string]string{"addr": u.addr, "home": s.home, "sessions": u.sessions, "transcripts": u.transcripts, "extra-args": u.extra, "user": u.User, "group": u.Group, "install-path": u.program} {
		if strings.ContainsAny(value, "\r\n\x00") || value == "" && name != "transcripts" && name != "extra-args" {
			return nil, fmt.Errorf("--%s is empty, or more than one line", name)
		}
	}
	before, err := os.ReadFile(systemdDefaultPath(s.name))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read %s: %w; rewriting it would drop every key install-systemd does not write", systemdDefaultPath(s.name), err)
	}
	transcripts := ""
	if u.transcripts != "" {
		transcripts = "--transcripts=" + u.transcripts
	}
	given, hides := "", secretsIn(strings.Fields(u.extra))
	for _, name := range slices.Sorted(maps.Keys(u.tokens)) { // where they always stood, for the build before
		given, hides = given+name+"="+quoteSystemdEnvironmentValue(u.tokens[name])+"\n", append(hides, u.tokens[name])
	}
	defaults, kept := keepSystemdEnvironment(fmt.Sprintf(`SUBROUTER_ADDR=%s
SUBROUTER_STATE_DIR=%s
SUBROUTER_SESSIONS=%s
SUBROUTER_TRANSCRIPTS=%s
SUBROUTER_TRANSCRIPT_ARGS=%s
SUBROUTER_SR_SWITCH_INTERVAL=%s
SUBROUTER_EXTRA_ARGS=%s
`, u.addr, s.home, u.sessions, u.transcripts, quoteSystemdEnvironmentValue(transcripts), u.interval, quoteSystemdEnvironmentValue(u.extra))+given, string(before))
	mode := os.FileMode(0o644)
	if given != "" || slices.ContainsFunc(slices.Collect(maps.Values(kept)), func(name string) bool { return strings.HasSuffix(name, "_TOKEN") }) {
		mode = 0o600
	}
	unit, err := s.render("--sessions ${SUBROUTER_SESSIONS} $SUBROUTER_TRANSCRIPT_ARGS --sr-switch-interval ${SUBROUTER_SR_SWITCH_INTERVAL} $SUBROUTER_EXTRA_ARGS", "")
	return []serviceFile{
		{path: systemdDefaultPath(s.name), body: defaults, mode: noWiderThanExisting(mode, systemdDefaultPath(s.name)), kept: kept, hides: hides},
		{path: s.unit(), body: unit, mode: 0o644},
		{path: serverUnitPath(s.name, "socket"), body: fmt.Sprintf(systemdSocketUnit, u.addr, s.name), mode: 0o644},
	}, err
}

// noWiderThanExisting drops each permission of others that the file at path does not give them already: what somebody added to it by
// hand must not become readable by an install.
func noWiderThanExisting(mode os.FileMode, path string) os.FileMode {
	if info, err := os.Stat(path); err == nil {
		mode = mode&^0o077 | mode&info.Mode().Perm()&0o077
	}
	return mode
}

func (s *systemd) prepare() error {
	if s.server == nil {
		return os.MkdirAll(s.state, 0o700) // systemd starts no unit whose folder is not there
	}
	u := s.server
	for _, name := range u.legacy {
		_ = s.systemctl("disable", "--now", name) // which fails where there is none
	}
	u.moves = !slices.Equal(s.socketOpens(), []string{u.addr})
	if s.runner.Run("getent", "group", u.Group) != nil {
		if err := s.runner.Run("groupadd", "--system", u.Group); err != nil {
			return err
		}
	}
	if s.runner.Run("id", "-u", u.User) != nil {
		if err := s.runner.Run("useradd", "--system", "--gid", u.Group, "--home-dir", s.home, "--create-home", "--shell", "/usr/sbin/nologin", u.User); err != nil {
			return err
		}
	}
	folders := []string{s.home, filepath.Join(s.home, ".codex"), filepath.Join(s.home, "codex"), filepath.Join(s.home, "codex", "accounts"), filepath.Dir(u.sessions), "/var/log/" + s.name}
	if u.transcripts != "" {
		folders = append(folders, u.transcripts)
	}
	for _, folder := range folders {
		if err := os.MkdirAll(folder, 0o750); err != nil {
			return err
		}
	}
	for _, name := range u.legacy {
		old := filepath.Join(filepath.Dir(systemdServiceHome), name)
		if old == s.home || !sameFile(old, old) {
			continue
		}
		if err := errors.Join(s.runner.Run("cp", "-a", "-n", old+"/.", s.home+"/"), storepath.MigrateCodexDir(filepath.Join(s.home, "codex"), filepath.Join(s.home, ".codex-accounts")),
			s.runner.Run("chown", "-R", u.User+":"+u.Group, s.home)); err != nil {
			return fmt.Errorf("take over the accounts of %s from %s: %w", name, old, err)
		}
	}
	if err := s.runner.Run("chown", append([]string{u.User + ":" + u.Group}, folders...)...); err != nil {
		return err
	}
	if err := s.places().keepGiven(u.tokens); err != nil {
		return err
	}
	// The daemon could not read a config.json and the tokens that root began before the folder had its owner. -h, since the service may have made a link of it.
	tokens := s.places().tokens().Path
	for _, file := range append(config.Files(s.home), config.PathIn(s.home)+".lock", filepath.Join(s.home, begunFile), tokens, tokens+".lock") {
		if _, err := os.Lstat(file); err == nil {
			if err := s.runner.Run("chown", "-h", u.User+":"+u.Group, file); err != nil {
				return err
			}
		}
	}
	return s.listen(false)
}

// listen has config.json say the address that systemd opens, or with check looks whether it can: others do not reach a daemon that has
// no administrator's token.
func (s *systemd) listen(check bool) error {
	settings, _, _, err := config.Load(s.home)
	if err != nil || config.Exists(s.home) && (!s.server.addrGiven || settings.Listen == s.server.addr) {
		return err
	}
	if old := s.places(); check && !old.silent() { // an install begins the file with these first
		settings = config.Default()
		if b := old.into(&settings); settings.Listen == s.server.addr || slices.ContainsFunc(b.rows, func(row accesstoken.Token) bool { return row.Name == sharedAdmin }) {
			return nil
		}
	}
	next := settings
	next.Listen = s.server.addr
	if err := reachable(s.home, settings, next); err != nil || check {
		return err
	}
	return config.Change(s.home, "listen", func(settings *config.Settings) error { settings.Listen = s.server.addr; return nil })
}

// load has systemd read the files and starts the daemon anew: enable --now would leave a service that runs on its old file.
func (s *systemd) load() error {
	if err := s.systemctl("daemon-reload"); err != nil {
		return err
	}
	if s.server == nil {
		if err := s.systemctl("enable", s.name); err != nil {
			return err
		}
		if err := s.systemctl("restart", s.name); err != nil {
			return err
		}
		// Else systemd ends all of a person's services when the last login of theirs ends.
		if s.runner.Run("loginctl", "enable-linger") != nil {
			fmt.Fprintf(os.Stderr, "The daemon ends when you log out. To have it stay: sudo loginctl enable-linger %s\n", os.Getenv("USER"))
		}
		return nil
	}
	if err := s.systemctl("enable", s.name+".socket", s.name); err != nil {
		return err
	}
	if s.server.moves {
		// systemd keeps the old address open until the socket's own unit starts anew, which it does only while nobody has the socket. For
		// nothing else: who comes while the old daemon ends its answers waits in an open socket, and is reset by a closed one.
		if err := s.systemctl("stop", s.name); err != nil {
			return err
		}
		if err := s.systemctl("restart", s.name+".socket"); err != nil {
			return err
		}
	}
	return s.systemctl("restart", s.name)
}

func (s *systemd) start() error { return s.systemctl("start", s.name) }

// units are what stopping is about. The socket of a server goes first, or the next connection starts the service again.
func (s *systemd) units() []string {
	if s.server != nil {
		return []string{s.name + ".socket", s.name}
	}
	return []string{s.name}
}

func (s *systemd) stop() error    { return s.systemctl(append([]string{"stop"}, s.units()...)...) }
func (s *systemd) restart() error { return s.systemctl("restart", s.name) }

func (s *systemd) remove() error {
	_ = s.systemctl(append([]string{"disable", "--now"}, s.units()...)...)
	files := []string{s.unit()}
	if s.server != nil {
		files = append(files, serverUnitPath(s.name, "socket"))
	}
	for _, file := range files {
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return s.systemctl("daemon-reload")
}

func (s *systemd) logs(ctx context.Context) *exec.Cmd {
	words := []string{"--unit", s.name, "--lines", "100", "--follow"}
	if s.server == nil {
		words = append([]string{"--user"}, words...)
	}
	return exec.CommandContext(ctx, "journalctl", words...)
}

// installSystemd is `sudo sr install-systemd`: the service of a server. What is not said on the command line stays as it is
// there, since the address of a box that only a tailnet reaches must not become every address by an install.
func installSystemd(args []string) error {
	s, how, err := parseInstallSystemd(args)
	if err != nil {
		return err
	}
	if !how.dryRun {
		if err := s.refusal(); err != nil {
			return err
		}
	}
	// A slip that is typed now is refused. What a build before knew stands there since then, and must not hold up a new one.
	before := slipsIn(readDefaultValue(systemdDefaultPath(s.name), "SUBROUTER_EXTRA_ARGS"))
	slips := slipsIn(s.server.extra)
	if typed := slices.DeleteFunc(slices.Clone(slips), func(word string) bool { return slices.Contains(before, word) }); len(typed) > 0 {
		return fmt.Errorf("--extra-args: serve does not know %s, or cannot read the value behind it. Nothing was changed. What it knows: subrouter serve --help", strings.Join(typed, ", "))
	}
	if err := errors.Join(s.besideOthers(), s.listen(true)); err != nil {
		return err
	}
	if err := install(s, *how); err != nil || len(slips) == 0 {
		return err
	}
	fmt.Fprintf(how.errOut, "warning: serve does not know %s, or cannot read the value behind it. Take it out: sudo sr install-systemd --service %s --extra-args \"...\", with the other words of SUBROUTER_EXTRA_ARGS in %s\n", strings.Join(slips, ", "), s.name, systemdDefaultPath(s.name))
	return nil
}

// besideOthers refuses what two services cannot share: the unit of another program, an address, and a state folder, in which two daemons
// would write over each other's files.
func (s *systemd) besideOthers() error {
	others := serversServices()
	if s.installed() && !slices.ContainsFunc(others, func(one *systemd) bool { return one.name == s.name }) {
		return fmt.Errorf("--service %s: %s is another program's. Nothing was changed", s.name, s.unit())
	}
	for _, other := range others {
		switch {
		case other.name == s.name || !other.installed():
		case other.opens(s.server.addr):
			return fmt.Errorf("%s has the address %s. Give this one another: --addr 127.0.0.1:31500. Nothing was changed", other.describe(), s.server.addr)
		case filepath.Clean(other.home) == filepath.Clean(s.home):
			return fmt.Errorf("%s keeps its logins and settings in %s. Give this one a folder of its own, with --home. Nothing was changed", other.describe(), other.home)
		}
	}
	return nil
}

// slipsIn names the words of --extra-args that serve does not know, and the flags whose value it cannot read. The values may be secrets.
func slipsIn(extra string) (slips []string) {
	w := &worker{}
	parser := w.parser()
	var known []flagWord
	known, w.unknown = splitWords(strings.Fields(extra), parser)
	for _, one := range known {
		if its := parser.Lookup(one.name); its == nil || its.Value.Set(one.value) != nil {
			slips = append(slips, "--"+one.name)
		}
	}
	return append(slips, w.notKnown()...)
}

// parseInstallSystemd reads the line over what the service that it names says.
func parseInstallSystemd(args []string) (*systemd, *installation, error) {
	return parseInstallOf(cmp.Or(flagsIn(args)["service"], defaultSystemdServiceName), args)
}

func parseInstallOf(service string, args []string) (*systemd, *installation, error) {
	s := serversService(service)
	u := s.server
	if err := refuseOptions("install-systemd", args); err != nil {
		return nil, nil, err
	}
	flags := flag.NewFlagSet("install-systemd", flag.ContinueOnError)
	flags.StringVar(&s.name, "service", s.name, "name of the service. A second one on this machine needs another, and an --addr of its own; its folder is /var/lib/<name>")
	flags.StringVar(&s.home, "home", s.home, "folder of the service")
	flags.StringVar(&u.User, "user", u.User, "system user")
	flags.StringVar(&u.Group, "group", u.Group, "system group that its files belong to; with --user alone it has the user's name")
	flags.StringVar(&u.program, "install-path", u.program, "where the program goes, with sr and cx beside it, on a machine that keeps /usr/local as it is")
	flags.StringVar(&u.addr, "addr", config.DefaultListen, "the address that systemd opens, written to config.json as listen; one that other machines reach needs an administrator's token first (subrouter token mint)")
	flags.StringVar(&u.sessions, "sessions", filepath.Join(s.home, "sessions.json"), "which account each chat has")
	flags.StringVar(&u.transcripts, "transcripts", "", "folder for transcripts, which nobody keeps by default")
	flags.StringVar(&u.interval, "sr-switch-interval", "10m", "how often the accounts' limits are read; 0 is never")
	flags.StringVar(&u.interval, "cx-switch-interval", "10m", "the older name of --sr-switch-interval")
	type secret struct {
		name, value string
		typed       bool // on standard input, a line for each in this order
	}
	secrets := []*secret{{name: "admin"}, {name: "account-import"}, {name: "proxy"}}
	for i, what := range []string{"an administrator's token that you made up", "one that adds and removes accounts alone", "one for turns"} {
		flags.StringVar(&secrets[i].value, secrets[i].name+"-token", "", what+". Each becomes an access token (subrouter token list), and one of its own for each caller is better: subrouter token mint")
		flags.BoolVar(&secrets[i].typed, secrets[i].name+"-token-stdin", false, "the same, read from standard input: a line for each that is asked for so, in the order of admin, account-import, proxy")
	}
	names := flags.Bool("install-aliases", true, "install sr and cx, links to the program, beside it")
	replace := flags.Bool("replace-legacy", true, "end a service called switchboard or gateway, as Subrouter was before it had its name, and take over its accounts and its extra words. "+
		"Without this word that is done only where its environment file shows that it is one")
	flags.StringVar(&u.extra, "extra-args", "", "more words for subrouter serve")
	how := installFlags(flags)
	if err := flags.Parse(args); err != nil {
		return nil, nil, err
	}
	if !systemdName.MatchString(s.name) {
		return nil, nil, fmt.Errorf("--service %q: a name has letters, digits, dots and dashes alone. Nothing was changed", s.name)
	}
	u.tokens = map[string]string{}
	for _, one := range secrets {
		if one.typed {
			if one.value != "" {
				return nil, nil, fmt.Errorf("--%[1]s-token and --%[1]s-token-stdin cannot be used together", one.name)
			}
			line, _ := systemdTokenLines.ReadString('\n')
			if one.value = strings.TrimSpace(line); one.value == "" {
				return nil, nil, fmt.Errorf("--%s-token-stdin: there is no line for it on standard input. Nothing was changed", one.name)
			}
		}
		if one.value != "" {
			u.tokens["SUBROUTER_"+strings.ToUpper(strings.ReplaceAll(one.name, "-", "_"))+"_TOKEN"] = one.value
		}
	}
	given := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { given[f.Name] = true })
	s.state, u.addrGiven = s.home, given["addr"]
	given["sr-switch-interval"] = given["sr-switch-interval"] || given["cx-switch-interval"]
	if !*names {
		how.names = map[string]string{"sr": "", "cx": ""}
	}
	if given["user"] && !given["group"] {
		u.Group = u.User
	}
	if !given["sessions"] {
		u.sessions = filepath.Join(s.home, "sessions.json")
	}
	for name, one := range map[string]struct {
		key  string
		into *string
	}{"addr": {"SUBROUTER_ADDR", &u.addr}, "sessions": {"SUBROUTER_SESSIONS", &u.sessions}, "transcripts": {"SUBROUTER_TRANSCRIPTS", &u.transcripts},
		"sr-switch-interval": {"SUBROUTER_SR_SWITCH_INTERVAL", &u.interval}, "extra-args": {"SUBROUTER_EXTRA_ARGS", &u.extra}} {
		if value := readDefaultValue(systemdDefaultPath(s.name), one.key); value != "" && !given[name] {
			*one.into = value
		}
	}
	if settings, _, _, err := config.Load(s.home); err == nil && config.Exists(s.home) && !given["addr"] {
		u.addr = settings.Listen
	}
	for _, name := range []string{"switchboard", "gateway"} {
		key := strings.ToUpper(name) + "_EXTRA_ARGS"
		body, _ := os.ReadFile(systemdDefaultPath(name))
		is := slices.ContainsFunc(strings.Split(string(body), "\n"), func(line string) bool { return systemdEnvironmentKey(line) == key })
		if *replace && (is || given["replace-legacy"]) {
			u.legacy = append(u.legacy, name)
			if u.extra == "" && !given["extra-args"] {
				u.extra = readDefaultValue(systemdDefaultPath(name), key)
			}
		}
	}
	return s, how, nil
}

// systemdTokenLines is where the installer reads its tokens. A variable for tests.
var systemdTokenLines = bufio.NewReader(os.Stdin)

var systemdName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// readDefaultValue is what an environment file sets name to: by its last line for it, as systemd has it.
func readDefaultValue(path, name string) (value string) {
	body, _ := os.ReadFile(path)
	for line := range strings.Lines(string(body)) {
		if systemdEnvironmentKey(line) == name {
			_, said, _ := strings.Cut(line, "=")
			value = parseSystemdEnvironmentValue(strings.TrimSpace(said))
		}
	}
	return value
}

// keepSystemdEnvironment is the environment file with each line of the one before that sets something else, or says something, and the
// lines that set something. An install once dropped them (PATCHES §37).
func keepSystemdEnvironment(rendered, previous string) (whole string, kept map[string]string) {
	kept = map[string]string{}
	ours := map[string]bool{}
	for line := range strings.Lines(rendered) {
		ours[systemdEnvironmentKey(line)] = true
	}
	for line := range strings.Lines(previous) {
		if name := systemdEnvironmentKey(line); strings.TrimSpace(line) != "" && (name == "" || !ours[name]) {
			line = strings.TrimRight(line, "\n") + "\n"
			if rendered += line; name != "" {
				kept[line] = name
			}
		}
	}
	return rendered, kept
}

// systemdEnvironmentKey is the name that a line of an environment file sets, "" for any other line.
func systemdEnvironmentKey(line string) string {
	line = strings.TrimSpace(line)
	name, _, sets := strings.Cut(line, "=")
	if !sets || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
		return ""
	}
	return strings.TrimSpace(name)
}

// An environment file escapes a quote and a backslash inside quotes, and nothing else. These two belong together.
var systemdEnvironmentEscapes = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

func quoteSystemdEnvironmentValue(value string) string {
	return `"` + systemdEnvironmentEscapes.Replace(value) + `"`
}

func parseSystemdEnvironmentValue(value string) string {
	if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
		return value
	}
	return strings.NewReplacer(`\\`, `\`, `\"`, `"`).Replace(value[1 : len(value)-1])
}

// systemdQuote is a value as a unit has it. A percent sign begins a specifier there, inside quotes too.
func systemdQuote(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "\n", `\n`, "\r", `\r`, "\t", `\t`).Replace(value) + `"`
}

// systemdWords is the words of a line of a unit, as systemdQuote writes them.
func systemdWords(line string) (words []string) {
	var word strings.Builder
	quoted, open := false, false
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case c == '"':
			quoted, open = !quoted, true
		case c == '\\' && i+1 < len(line):
			i++
			word.WriteString(cmp.Or(map[byte]string{'n': "\n", 'r': "\r", 't': "\t"}[line[i]], string(line[i])))
		case c == '%' && i+1 < len(line) && line[i+1] == '%':
			i++
			word.WriteByte('%')
		case (c == ' ' || c == '\t') && !quoted:
			if open || word.Len() > 0 {
				words = append(words, word.String())
			}
			word.Reset()
			open = false
		default:
			word.WriteByte(c)
		}
	}
	if open || word.Len() > 0 {
		words = append(words, word.String())
	}
	return words
}

// render is the unit. address is what an older one had serve open: this build's supervisor does not read it, and that of a build before
// opens it when somebody goes back.
func (s *systemd) render(words, address string) (string, error) {
	quote := func(value string) string { return value }
	if s.server == nil {
		quote = systemdQuote
	}
	var out bytes.Buffer
	err := systemdUnit.Execute(&out, map[string]any{"Name": s.name, "Server": s.server, "Home": quote(s.home), "HomeIs": quote("HOME=" + s.home), "State": quote(s.state), "Program": quote(s.program()),
		"Control": quote(filepath.Join(s.state, "supervisor.sock")), "Defaults": systemdDefaultPath(s.name), "Address": address, "OldLogins": quote("-" + filepath.Join(s.home, ".codex-accounts")), "Words": words})
	return out.String(), err
}

// A start that fails is tried again for ever: after a reboot the address may come later than the daemon. What a unit binds or may write
// has to be there, or systemd does not start it at all. A line of a person's unit that is changed or goes here has to be named in files,
// among those that are gone.
var systemdUnit = template.Must(template.New("unit").Parse(`[Unit]
Description={{if .Server}}Subrouter AI agent router{{else}}Subrouter local credential proxy{{end}}
Wants=network-online.target
{{- if .Server}}
Requires={{.Name}}.socket
After=network-online.target {{.Name}}.socket
{{- else}}
After=network-online.target
{{- end}}
StartLimitIntervalSec=0

[Service]
Type=simple
{{- if .Server}}
Sockets={{.Name}}.socket
User={{.Server.User}}
Group={{.Server.Group}}
WorkingDirectory={{.Home}}
{{- end}}
Environment={{.HomeIs}}
{{- if .Server}}
EnvironmentFile=-{{.Defaults}}
{{- end}}
ExecStart={{.Program}} supervise{{with .Address}} --addr {{.}}{{end}} --control-socket {{.Control}} --worker-bin {{.Program}} --drain-timeout 7m -- {{.Words}}
{{- if .Server}}
ExecReload={{.Program}} supervise --reload --control-socket {{.Control}} --worker-bin {{.Program}} -- {{.Words}}
{{- end}}
Restart=on-failure
RestartSec=3
TimeoutStopSec=10min
KillMode=mixed
OOMPolicy=continue
NoNewPrivileges=true
PrivateTmp=true
{{- if .Server}}
ProtectSystem=full
ProtectHome=true
MemorySwapMax=0
ReadWritePaths={{.Home}} /var/log/{{.Name}}
{{- else}}
UMask=0077
ProtectSystem=strict
ProtectHome=read-only
ReadWritePaths={{.State}} {{.OldLogins}}
RestrictSUIDSGID=true
{{- end}}

[Install]
WantedBy={{if .Server}}multi-user.target{{else}}default.target{{end}}
`))

// systemdSocketUnit binds with IP_FREEBIND, since a box has its tailnet address only once Tailscale is up, long after sockets are opened at
// boot. A plain bind fails, systemd does not try a socket again, and the box stays down (PATCHES §37). An order after tailscaled
// would be a circle.
const systemdSocketUnit = `[Unit]
Description=Subrouter AI agent router socket

[Socket]
ListenStream=%s
FreeBind=true
NoDelay=true
Service=%s.service

[Install]
WantedBy=sockets.target
`

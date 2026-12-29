package main

import (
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
	"runtime"
	"slices"
	"strings"
	"text/template"
	"time"

	"github.com/discordwell/subrouter/internal/config"
)

const defaultSystemdServiceName = "subrouter"

// systemd is a person's daemon on Linux, or that of a server, which root installs, which has a user of its own, and whose address
// systemd opens before the network is there.
type systemd struct {
	home   string
	state  string
	words  map[string]string // what serve is told, beside what the unit says already
	server *serverUnit       // nil for a person's
	runner taskRunner
}

// serverUnit is what /etc/default/subrouter says beside the unit.
type serverUnit struct {
	user, addr, sessions, transcripts, interval, extra string
	addrGiven                                          bool // on this command line, and so what config.json shall say
	moves                                              bool // to another address than the one that systemd has open
}

// systemdEtcDir is /etc, and in a test a folder of its own.
var systemdEtcDir = "/etc"

func systemdDefaultPath() string {
	return filepath.Join(systemdEtcDir, "default", defaultSystemdServiceName)
}

func serverUnitPath(kind string) string {
	return filepath.Join(systemdEtcDir, "systemd", "system", defaultSystemdServiceName+"."+kind)
}

// socketOpens is the addresses that a server's socket has systemd open.
func socketOpens() (addresses []string) {
	body, _ := os.ReadFile(serverUnitPath("socket"))
	for line := range strings.Lines(string(body)) {
		if address, is := strings.CutPrefix(strings.TrimSpace(line), "ListenStream="); is {
			addresses = append(addresses, address)
		}
	}
	return addresses
}

func userSystemdUnitPath(home string) string {
	return filepath.Join(home, ".config", "systemd", "user", defaultSystemdServiceName+".service")
}

func serversService() *systemd {
	return &systemd{home: systemdServiceHome, state: systemdServiceHome, server: &serverUnit{user: "subrouter"}, runner: commandRunner{}}
}

func (s *systemd) unit() string {
	if s.server != nil {
		return serverUnitPath("service")
	}
	return userSystemdUnitPath(s.home)
}

func (s *systemd) program() string {
	if s.server != nil {
		return "/usr/local/bin/subrouter"
	}
	return filepath.Join(s.home, ".local", "bin", "subrouter")
}

func (s *systemd) describe() string {
	if s.server != nil {
		return defaultSystemdServiceName + ".service"
	}
	return defaultSystemdServiceName + ".service (user)"
}

// sr is how somebody types sr for the daemon of a server: as its own user, since it can read what that one writes and nothing of root's.
func (s *systemd) sr() string {
	user := s.server.user
	body, _ := os.ReadFile(s.unit())
	for _, line := range unitLines(string(body)) {
		if name, is := strings.CutPrefix(line.text, "User="); is {
			user = name
		}
	}
	return fmt.Sprintf(`sudo -H -u %s env "PATH=$PATH" SUBROUTER_STATE_DIR=%s %s`, user, s.places().stateDir, filepath.Join(filepath.Dir(s.program()), "sr"))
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
	if found := slices.DeleteFunc([]string{serverUnitPath("service"), serverUnitPath("socket")}, func(path string) bool { _, err := os.Stat(path); return err != nil }); len(found) > 0 {
		return fmt.Errorf("this machine has a Subrouter for all its users, which would be in the way of your own (%s). To take it away: sudo systemctl disable --now subrouter.service subrouter.socket, and delete these files", strings.Join(found, ", "))
	}
	if err := s.systemctl("show-environment"); err != nil {
		return errors.New("this machine has no systemd for " + cmp.Or(os.Getenv("USER"), "you"))
	}
	return nil
}

// places are what the unit says, and on a server the environment file that it reads.
func (s *systemd) places() oldPlaces {
	was := oldPlaces{env: map[string]string{}, stateDir: s.state}
	body, err := os.ReadFile(s.unit())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		was.unread = s.unit()
	}
	var words []string
	for _, line := range unitLines(string(body)) {
		switch key, value, _ := strings.Cut(line.text, "="); key {
		case "Environment":
			for _, one := range systemdWords(value) {
				name, value, _ := strings.Cut(one, "=")
				was.env[name] = value
			}
		case "ExecStart":
			words = systemdWords(value)
		}
	}
	if s.server != nil {
		defaults, _ := os.ReadFile(systemdDefaultPath())
		for line := range strings.Lines(string(defaults)) {
			if name := systemdEnvironmentKey(line); name != "" {
				was.env[name] = readDefaultValue(systemdDefaultPath(), name)
			}
		}
		words = append([]string{"--"}, strings.Fields(was.env["SUBROUTER_EXTRA_ARGS"])...)
		if addr := was.env["SUBROUTER_ADDR"]; addr != "" {
			words = append(words, "--addr", addr)
		}
	}
	was.flags, was.words = flagsIn(words), servesWith(words)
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
	unit, err := s.render(strings.Join(words, " "))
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
// render writes no more has to stand there, or it is taken for a person's and stays for ever. A unit that has all of ours already stays as
// it is, to the byte.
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
			stay := slices.DeleteFunc(slices.Clone(words), func(word string) bool { name, _, _ := strings.Cut(word, "="); return name == "HOME" || isMoved(name) })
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
	for name, value := range map[string]string{"addr": u.addr, "home": s.home, "sessions": u.sessions, "transcripts": u.transcripts, "extra-args": u.extra, "user": u.user} {
		if strings.ContainsAny(value, "\r\n\x00") || value == "" && name != "transcripts" && name != "extra-args" {
			return nil, fmt.Errorf("--%s is empty, or more than one line", name)
		}
	}
	before, err := os.ReadFile(systemdDefaultPath())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read %s: %w; rewriting it would drop every key install-systemd does not write", systemdDefaultPath(), err)
	}
	transcripts := ""
	if u.transcripts != "" {
		transcripts = "--transcripts=" + u.transcripts
	}
	defaults, kept := keepSystemdEnvironment(fmt.Sprintf(`SUBROUTER_ADDR=%s
SUBROUTER_STATE_DIR=%s
SUBROUTER_SESSIONS=%s
SUBROUTER_TRANSCRIPTS=%s
SUBROUTER_TRANSCRIPT_ARGS=%s
SUBROUTER_SR_SWITCH_INTERVAL=%s
SUBROUTER_EXTRA_ARGS=%s
`, u.addr, s.home, u.sessions, u.transcripts, quoteSystemdEnvironmentValue(transcripts), u.interval, quoteSystemdEnvironmentValue(u.extra)), string(before))
	mode := os.FileMode(0o644)
	if slices.ContainsFunc(slices.Collect(maps.Values(kept)), func(name string) bool { return strings.HasSuffix(name, "_TOKEN") }) {
		mode = 0o600
	}
	unit, err := s.render("--sessions ${SUBROUTER_SESSIONS} $SUBROUTER_TRANSCRIPT_ARGS --sr-switch-interval ${SUBROUTER_SR_SWITCH_INTERVAL} $SUBROUTER_EXTRA_ARGS")
	return []serviceFile{
		{path: systemdDefaultPath(), body: defaults, mode: noWiderThanExisting(mode, systemdDefaultPath()), kept: kept, hides: secretsIn(strings.Fields(u.extra))},
		{path: s.unit(), body: unit, mode: 0o644},
		{path: serverUnitPath("socket"), body: fmt.Sprintf(systemdSocketUnit, u.addr), mode: 0o644},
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
	u.moves = !slices.Equal(socketOpens(), []string{u.addr})
	if s.runner.Run("getent", "group", u.user) != nil {
		if err := s.runner.Run("groupadd", "--system", u.user); err != nil {
			return err
		}
	}
	if s.runner.Run("id", "-u", u.user) != nil {
		if err := s.runner.Run("useradd", "--system", "--gid", u.user, "--home-dir", s.home, "--create-home", "--shell", "/usr/sbin/nologin", u.user); err != nil {
			return err
		}
	}
	folders := []string{s.home, filepath.Join(s.home, ".codex"), filepath.Join(s.home, "codex"), filepath.Join(s.home, "codex", "accounts"), filepath.Dir(u.sessions), "/var/log/subrouter"}
	if u.transcripts != "" {
		folders = append(folders, u.transcripts)
	}
	for _, folder := range folders {
		if err := os.MkdirAll(folder, 0o750); err != nil {
			return err
		}
	}
	if err := s.runner.Run("chown", append([]string{u.user + ":" + u.user}, folders...)...); err != nil {
		return err
	}
	// The daemon could not read a config.json that root began before the folder had its owner. -h, since the service may have made a link of it.
	for _, file := range config.Files(s.home) {
		if _, err := os.Lstat(file); err == nil {
			if err := s.runner.Run("chown", "-h", u.user+":"+u.user, file); err != nil {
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
		if err := s.systemctl("enable", defaultSystemdServiceName); err != nil {
			return err
		}
		if err := s.systemctl("restart", defaultSystemdServiceName); err != nil {
			return err
		}
		// Else systemd ends all of a person's services when the last login of theirs ends.
		if s.runner.Run("loginctl", "enable-linger") != nil {
			fmt.Fprintf(os.Stderr, "The daemon ends when you log out. To have it stay: sudo loginctl enable-linger %s\n", os.Getenv("USER"))
		}
		return nil
	}
	if err := s.systemctl("enable", defaultSystemdServiceName+".socket", defaultSystemdServiceName); err != nil {
		return err
	}
	if s.server.moves {
		// systemd keeps the old address open until the socket's own unit starts anew, which it does only while nobody has the socket. For
		// nothing else: who comes while the old daemon ends its answers waits in an open socket, and is reset by a closed one.
		if err := s.systemctl("stop", defaultSystemdServiceName); err != nil {
			return err
		}
		if err := s.systemctl("restart", defaultSystemdServiceName+".socket"); err != nil {
			return err
		}
	}
	return s.systemctl("restart", defaultSystemdServiceName)
}

func (s *systemd) start() error { return s.systemctl("start", defaultSystemdServiceName) }

// units are what stopping is about. The socket of a server goes first, or the next connection starts the service again.
func (s *systemd) units() []string {
	if s.server != nil {
		return []string{defaultSystemdServiceName + ".socket", defaultSystemdServiceName}
	}
	return []string{defaultSystemdServiceName}
}

func (s *systemd) stop() error    { return s.systemctl(append([]string{"stop"}, s.units()...)...) }
func (s *systemd) restart() error { return s.systemctl("restart", defaultSystemdServiceName) }

func (s *systemd) remove() error {
	_ = s.systemctl(append([]string{"disable", "--now"}, s.units()...)...)
	files := []string{s.unit()}
	if s.server != nil {
		files = append(files, serverUnitPath("socket"))
	}
	for _, file := range files {
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return s.systemctl("daemon-reload")
}

func (s *systemd) logs(ctx context.Context) *exec.Cmd {
	words := []string{"--unit", defaultSystemdServiceName, "--lines", "100", "--follow"}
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
	before := slipsIn(readDefaultValue(systemdDefaultPath(), "SUBROUTER_EXTRA_ARGS"))
	slips := slipsIn(s.server.extra)
	if typed := slices.DeleteFunc(slices.Clone(slips), func(word string) bool { return slices.Contains(before, word) }); len(typed) > 0 {
		return fmt.Errorf("--extra-args: serve does not know %s, or cannot read the value behind it. Nothing was changed. What it knows: subrouter serve --help", strings.Join(typed, ", "))
	}
	if err := s.listen(true); err != nil {
		return err
	}
	if err := install(s, *how); err != nil || len(slips) == 0 {
		return err
	}
	fmt.Fprintf(how.errOut, "warning: serve does not know %s, or cannot read the value behind it. Take it out: sudo sr install-systemd --extra-args \"...\", with the other words of SUBROUTER_EXTRA_ARGS in %s\n", strings.Join(slips, ", "), systemdDefaultPath())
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

func parseInstallSystemd(args []string) (*systemd, *installation, error) {
	s := serversService()
	u := s.server
	flags := flag.NewFlagSet("install-systemd", flag.ContinueOnError)
	flags.StringVar(&s.home, "home", s.home, "folder of the service")
	flags.StringVar(&u.user, "user", u.user, "system user, and its group")
	flags.StringVar(&u.addr, "addr", config.DefaultListen, "the address that systemd opens, written to config.json as listen; one that other machines reach needs an administrator's token first (subrouter token mint)")
	flags.StringVar(&u.sessions, "sessions", filepath.Join(systemdServiceHome, "sessions.json"), "which account each chat has")
	flags.StringVar(&u.transcripts, "transcripts", "", "folder for transcripts, which nobody keeps by default")
	flags.StringVar(&u.interval, "sr-switch-interval", "10m", "how often the accounts' limits are read; 0 is never")
	flags.StringVar(&u.extra, "extra-args", "", "more words for subrouter serve")
	how := installFlags(flags)
	if err := flags.Parse(args); err != nil {
		return nil, nil, err
	}
	given := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { given[f.Name] = true })
	s.state, u.addrGiven = s.home, given["addr"]
	for name, one := range map[string]struct {
		key  string
		into *string
	}{"addr": {"SUBROUTER_ADDR", &u.addr}, "sessions": {"SUBROUTER_SESSIONS", &u.sessions}, "transcripts": {"SUBROUTER_TRANSCRIPTS", &u.transcripts},
		"sr-switch-interval": {"SUBROUTER_SR_SWITCH_INTERVAL", &u.interval}, "extra-args": {"SUBROUTER_EXTRA_ARGS", &u.extra}} {
		if value := readDefaultValue(systemdDefaultPath(), one.key); value != "" && !given[name] {
			*one.into = value
		}
	}
	if settings, _, _, err := config.Load(s.home); err == nil && config.Exists(s.home) && !given["addr"] {
		u.addr = settings.Listen
	}
	return s, how, nil
}

func readDefaultValue(path, name string) string {
	body, _ := os.ReadFile(path)
	for line := range strings.Lines(string(body)) {
		if systemdEnvironmentKey(line) == name {
			_, value, _ := strings.Cut(line, "=")
			return parseSystemdEnvironmentValue(strings.TrimSpace(value))
		}
	}
	return ""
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

func (s *systemd) render(words string) (string, error) {
	quote := func(value string) string { return value }
	if s.server == nil {
		quote = systemdQuote
	}
	var out bytes.Buffer
	err := systemdUnit.Execute(&out, map[string]any{"Server": s.server, "Home": quote(s.home), "HomeIs": quote("HOME=" + s.home), "State": quote(s.state), "Program": quote(s.program()),
		"Control": quote(filepath.Join(s.state, "supervisor.sock")), "Defaults": systemdDefaultPath(), "OldLogins": quote("-" + filepath.Join(s.home, ".codex-accounts")), "Words": words})
	return out.String(), err
}

// A start that fails is tried again for ever: after a reboot the address may come later than the daemon. What a unit binds or may write
// has to be there, or systemd does not start it at all. A line of a person's unit that is changed or goes here has to be named in files,
// among those that are gone.
var systemdUnit = template.Must(template.New("unit").Parse(`[Unit]
Description={{if .Server}}Subrouter AI agent router{{else}}Subrouter local credential proxy{{end}}
Wants=network-online.target
{{- if .Server}}
Requires=subrouter.socket
After=network-online.target subrouter.socket
{{- else}}
After=network-online.target
{{- end}}
StartLimitIntervalSec=0

[Service]
Type=simple
{{- if .Server}}
Sockets=subrouter.socket
User={{.Server.User}}
Group={{.Server.User}}
WorkingDirectory={{.Home}}
{{- end}}
Environment={{.HomeIs}}
{{- if .Server}}
EnvironmentFile=-{{.Defaults}}
{{- end}}
ExecStart={{.Program}} supervise --control-socket {{.Control}} --worker-bin {{.Program}} --drain-timeout 7m -- {{.Words}}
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
ReadWritePaths={{.Home}} /var/log/subrouter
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

// User is for the template.
func (u *serverUnit) User() string { return u.user }

// systemdSocketUnit binds with IP_FREEBIND, since a box has its tailnet address only once Tailscale is up, long after sockets are opened at
// boot. A plain bind fails, systemd does not try a socket again, and the box stays down (PATCHES §37). An order after tailscaled
// would be a circle.
const systemdSocketUnit = `[Unit]
Description=Subrouter AI agent router socket

[Socket]
ListenStream=%s
FreeBind=true
NoDelay=true
Service=subrouter.service

[Install]
WantedBy=sockets.target
`

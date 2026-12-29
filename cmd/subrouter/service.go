package main

import (
	"bytes"
	"cmp"
	"context"
	"debug/buildinfo"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/fsutil"
)

// service is the daemon as this machine's service manager runs it. What is the same everywhere stands here: the order of an install,
// the program with its two other names, and what of an older file goes into the new one. launchd.go, systemd.go and windows_task.go
// have what differs.
type service interface {
	describe() string // the name by which a person finds it
	program() string  // the file that it starts
	// files is what the service consists of, as this program writes it with what older ones say. An older one that cannot be read is
	// an error, since what somebody added to it by hand would be lost.
	files() ([]serviceFile, error)
	places() oldPlaces // the settings that it says itself
	refusal() error    // why its manager cannot be asked for anything from here
	prepare() error    // makes what has to be there before the program and the files
	load() error       // reads the files and starts the daemon anew
	installed() bool
	start() error
	stop() error
	restart() error
	remove() error
	logs(context.Context) *exec.Cmd
}

type serviceFile struct {
	path string
	body string
	mode os.FileMode
	// Both are for a dry run, which people paste into a chat: what somebody added by hand, each part of body with its name, and the values
	// of words that name a secret.
	kept  map[string]string
	hides []string
}

// secretsIn is the values behind such flags as --bedrock-gateway-token.
func secretsIn(words []string) (secrets []string) {
	_, all := splitWords(words, flag.NewFlagSet("", flag.ContinueOnError))
	for name, value := range all {
		if value != "" && slices.ContainsFunc([]string{"token", "secret", "key"}, func(word string) bool { return strings.Contains(name, word) }) {
			secrets = append(secrets, value)
		}
	}
	return secrets
}

// installation is how install goes about it.
type installation struct {
	start, dryRun bool
	overNames     bool              // sr and cx are replaced though they are another tool's
	names         map[string]string // where sr and cx go, "" for one that is not wanted. One that is not in it lies where it usually does
	out, errOut   io.Writer         // of the command
	warnOfNames   bool              // sr or cx of another tool is left alone and said, where else the install is refused
}

// install puts the program and its service in their places. It asks for all that could refuse it before it writes anything: a service
// that was written and does not start leaves the old daemon beside a file that says otherwise, or none.
func install(s service, how installation) error {
	if how.start && !how.dryRun {
		if err := s.refusal(); err != nil {
			return err
		}
	}
	files, err := s.files()
	if err != nil {
		return err
	}
	if how.dryRun {
		if old := s.places(); !old.silent() {
			first := config.Default()
			tellLeft(how.errOut, old.into(&first).Left)
		}
		for _, file := range files {
			for _, part := range slices.Sorted(maps.Keys(file.kept)) {
				file.body = strings.ReplaceAll(file.body, "\n"+part, "\n")
				fmt.Fprintf(how.errOut, "dry run: installing would also keep %s from %s (value not shown)\n", file.kept[part], file.path)
			}
			for _, secret := range file.hides {
				file.body = strings.ReplaceAll(file.body, secret, "(not shown)")
			}
			fmt.Fprintln(how.out, file.body)
		}
		return nil
	}
	if err := s.places().beginTelling(how.out); err != nil {
		return err
	}
	if err := s.prepare(); err != nil {
		return err
	}
	if err := installProgram(s.program()); err != nil {
		return err
	}
	fmt.Fprintf(how.out, "Installed %s\n", s.program())
	if runtime.GOOS != "windows" {
		for _, name := range []string{"sr", "cx"} {
			path, said := how.names[name]
			if !said {
				path = filepath.Join(namesFolder(s), name)
			}
			if path == "" {
				continue
			}
			switch err := installName(s.program(), path, how.overNames); {
			case errors.Is(err, errForeignName) && how.warnOfNames:
				fmt.Fprintf(how.out, "warning: %s is another tool's, and stays. Call this one %s\n", path, s.program())
			case err != nil:
				return err
			}
		}
	}
	for _, file := range files {
		if body, err := os.ReadFile(file.path); err == nil && string(body) == file.body {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(file.path), 0o755); err != nil {
			return err
		}
		// One that is a link into somebody's own folder of settings is written there.
		if err := fsutil.WriteFileAtomic(symlinkTarget(file.path), []byte(file.body), file.mode); err != nil {
			return err
		}
		fmt.Fprintf(how.out, "Installed %s\n", file.path)
	}
	if !how.start {
		return nil
	}
	if err := s.load(); err != nil {
		return err
	}
	fmt.Fprintf(how.out, "Started %s\n", s.describe())
	return nil
}

// namesFolder is where sr and cx go: beside the program, and for a person where their shell looks, wherever the program is.
func namesFolder(s service) string {
	switch s := s.(type) {
	case *launchd:
		return filepath.Join(s.home, "bin")
	case *systemd:
		if s.server == nil {
			return filepath.Join(s.home, ".local", "bin")
		}
	}
	return filepath.Dir(s.program())
}

// isAsInstalled reports a service whose files this program would write the same.
func isAsInstalled(s service) bool {
	files, err := s.files()
	return err == nil && !slices.ContainsFunc(files, func(file serviceFile) bool {
		body, err := os.ReadFile(file.path)
		return err != nil || string(body) != file.body
	})
}

// installDaemon is `subrouter install-daemon`: a person's own service.
func installDaemon(args []string) error {
	s, err := personsService()
	if err != nil {
		return err
	}
	return installPersons(s, args)
}

// onAMac is the options that only launchd's service has, and what holds on another system.
var onAMac = map[string]string{
	"label":             "the service is called subrouter",
	"log-dir":           "the log lies in the journal, and sr daemon logs shows it",
	"working-directory": "the daemon runs in your home folder",
	"path":              "the service says its own PATH, and systemctl --user edit subrouter adds one",
}

func installPersons(s service, args []string) error {
	if err := refuseOptions("install-daemon", args); err != nil {
		return err
	}
	flags := flag.NewFlagSet("install-daemon", flag.ContinueOnError)
	program := flags.String("install-path", s.program(), "where the program goes")
	transcripts := flags.String("transcripts", "", "folder for transcripts, which nobody keeps by default")
	interval := flags.Duration("sr-switch-interval", defaultSRSwitchInterval, "how often the accounts' limits are read; 0 is never")
	flags.DurationVar(interval, "cx-switch-interval", defaultSRSwitchInterval, "the older name of --sr-switch-interval")
	how := installFlags(flags)
	names := map[string]*string{}
	wanted := map[string]*bool{}
	for _, name := range []string{"sr", "cx"} {
		wanted[name] = flags.Bool("install-"+name+"-shim", true, "install "+name+", a link to the program")
		names[name] = flags.String(name+"-shim-path", filepath.Join(namesFolder(s), name), "where "+name+" goes")
	}
	agent, mac := s.(*launchd)
	if mac {
		_, logs, folder, path := agent.as()
		flags.StringVar(&agent.label, "label", agent.label, "launchd label")
		flags.String("log-dir", logs, "folder of the daemon's log")
		flags.String("working-directory", folder, "folder that the daemon runs in")
		flags.String("path", path, "PATH of the daemon")
	} else {
		for name := range onAMac {
			flags.String(name, "", "on a Mac alone")
		}
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	words, bin := map[string]string{}, ""
	var elsewhere error
	flags.Visit(func(f *flag.Flag) { // what nobody typed stays as the last install left it
		if here := onAMac[f.Name]; here != "" && !mac {
			elsewhere = fmt.Errorf("--%s is for a Mac. Here %s. Nothing was changed", f.Name, here)
			return
		}
		switch f.Name {
		case "transcripts":
			words[f.Name] = *transcripts
		case "sr-switch-interval", "cx-switch-interval":
			words["sr-switch-interval"] = interval.String()
		case "install-path":
			bin = absolute(*program)
		case "log-dir":
			agent.logFolder = absolute(f.Value.String())
		case "working-directory":
			agent.folder = absolute(f.Value.String())
		case "path":
			agent.path = f.Value.String()
		}
	})
	if elsewhere != nil {
		return askedWrongly(elsewhere)
	}
	how.names = map[string]string{}
	for name, path := range names {
		if *wanted[name] {
			how.names[name] = absolute(*path)
		} else {
			how.names[name] = ""
		}
	}
	switch s := s.(type) {
	case *launchd:
		s.words, s.bin = words, bin
	case *systemd:
		s.words, s.bin = words, bin
	case *windowsTask:
		s.bin = bin
	}
	return install(s, *how)
}

func absolute(path string) string {
	if full, err := filepath.Abs(path); err == nil && path != "" {
		return full
	}
	return path
}

func installFlags(flags *flag.FlagSet) *installation {
	how := &installation{out: os.Stdout, errOut: os.Stderr}
	flags.BoolVar(&how.start, "start", true, "start the service, or start it anew")
	flags.BoolVar(&how.dryRun, "dry-run", false, "print the files of the service and write nothing")
	flags.BoolVar(&how.overNames, "force-shims", false, "replace an sr or cx that is another tool's")
	return how
}

// personsService is the service of whoever asks, installed or not.
func personsService() (service, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	switch runtime.GOOS {
	case "darwin":
		return &launchd{label: defaultDaemonLabel, home: home, runner: commandRunner{}}, nil
	case "linux":
		return personsSystemd(home), nil
	case "windows":
		folder := strings.TrimSpace(os.Getenv("LOCALAPPDATA"))
		if folder == "" {
			return nil, errors.New("LOCALAPPDATA is not set, so the daemon of this person cannot be found")
		}
		return &windowsTask{folder: filepath.Join(folder, "Subrouter"), runner: commandRunner{}}, nil
	}
	return nil, errors.New("no service manager is known on " + runtime.GOOS)
}

// servicesHere are those that may run a daemon on this machine, a person's first. One that is not installed says nothing, but for the
// environment file of a server, which stands without its unit while the server is set up.
func servicesHere() (all []service) {
	home, _ := os.UserHomeDir()
	for _, s := range []service{&launchd{label: defaultDaemonLabel, home: home}, personsSystemd(home)} {
		if s.installed() {
			all = append(all, s)
		}
	}
	for _, s := range serversServices() {
		all = append(all, s)
	}
	return all
}

// thisService is the one that runs this machine's daemon: the person's own, or a server's where there is that alone. Of several servers
// it is the one that has the address which this machine's programs ask, and else the one with the usual name.
func thisService() (service, error) {
	s, err := personsService()
	if own, ok := s.(*systemd); ok && !own.installed() {
		servers := slices.DeleteFunc(serversServices(), func(s *systemd) bool { return !s.installed() })
		for _, server := range servers {
			if server.opens(hostOf(localBaseURL())) {
				return server, nil
			}
		}
		if len(servers) > 0 && servers[0].name == defaultSystemdServiceName {
			return servers[0], nil
		}
	}
	return s, err
}

// asServer is s where it is a server's service, else nil.
func asServer(s service) *systemd {
	if server, is := s.(*systemd); is && server.server != nil {
		return server
	}
	return nil
}

// serveWords is what the service has serve start with: its cloud.json, what it was told before and this build knows, and what is asked
// for now in place of that. The addresses stand in config.json, and nowhere else.
func serveWords(home string, before []string, asked map[string]string) ([]string, error) {
	cloud, err := filepath.Abs(cmp.Or(strings.TrimSpace(os.Getenv("SUBROUTER_CLOUD_CONFIG")), filepath.Join(home, ".config", "subrouter", "cloud.json")))
	if err != nil {
		return nil, err
	}
	words, parser := []string{"--cloud-config", cloud}, (&worker{}).parser()
	old, _ := splitWords(before, parser)
	was := oldPlaces{flags: flagsIn(before)}
	for _, flag := range old {
		_, now := asked[flag.name]
		if its := parser.Lookup(flag.name); now || its == nil || flag.name == "cloud-config" || was.isMoved("--"+flag.name) ||
			its.Value.Set(flag.value) != nil || its.Value.String() == its.DefValue {
			continue
		}
		words = append(words, flag.words...)
	}
	for _, name := range slices.Sorted(maps.Keys(asked)) {
		if asked[name] != "" {
			words = append(words, "--"+name, asked[name])
		}
	}
	return words, nil
}

// installProgram copies the program that runs. The copy gets its name when it is whole, since a service may start it at any moment.
func installProgram(to string) error {
	own, err := os.Executable()
	if err == nil {
		own, err = filepath.EvalSymlinks(own)
	}
	if err != nil || sameFile(own, to) {
		return err
	}
	from, err := os.Open(own)
	if err != nil {
		return err
	}
	defer from.Close()
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	if err := errors.Join(writeProgram(to+".new", from)); err != nil {
		_ = os.Remove(to + ".new")
		return err
	}
	return os.Rename(to+".new", to)
}

// errForeignName is an sr or cx that an install would have to delete although it is no Subrouter.
var errForeignName = errors.New("not a subrouter binary or a symlink to one")

// subrouterMainPackage is this program's main package. One built before PATCHES 106 renamed the module, upstream's releases among
// them, has preRenameMainPackage, and its sr and cx are Subrouter's to replace all the same.
const (
	subrouterMainPackage = "github.com/discordwell/subrouter/cmd/subrouter"
	preRenameMainPackage = "github.com/manaflow-ai/subrouter/cmd/subrouter"
)

// installName links name to the program. One that belongs to another tool is replaced only with over. The link is made beside it and
// renamed, so a failure leaves no gap.
func installName(program, name string, over bool) error {
	if sameFile(program, name) {
		return nil
	}
	if ours, err := isSubroutersName(name); err != nil {
		return err
	} else if !ours && !over {
		return fmt.Errorf("refusing to replace %s: %w; move it aside or rerun with --force-shims", name, errForeignName)
	}
	if info, err := os.Lstat(name); err == nil && info.IsDir() {
		return fmt.Errorf("refusing to replace %s: it is a directory", name)
	}
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	link := fmt.Sprintf("%s.tmp-%d", name, os.Getpid())
	_ = os.Remove(link)
	if err := os.Symlink(program, link); err != nil {
		return err
	}
	if err := os.Rename(link, name); err != nil {
		_ = os.Remove(link)
		return err
	}
	return nil
}

// isSubroutersName reports a name that is free, or already Subrouter's: a link to a file called subrouter, also one that is gone, or
// to a Subrouter by another name, or the program itself.
func isSubroutersName(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return info.Mode().IsRegular() && isSubrouterBinary(path), nil
	}
	target, err := os.Readlink(path)
	return err == nil && (filepath.Base(target) == "subrouter" || isSubrouterBinary(symlinkTarget(path))), err
}

func isSubrouterBinary(path string) bool {
	info, err := buildinfo.ReadFile(path)
	return err == nil && (info.Path == subrouterMainPackage || info.Path == preRenameMainPackage)
}

func sameFile(left, right string) bool {
	leftInfo, leftErr := os.Stat(left)
	rightInfo, rightErr := os.Stat(right)
	return leftErr == nil && rightErr == nil && os.SameFile(leftInfo, rightInfo)
}

// symlinkTarget is the file that a write to path lands in: itself, or what its links lead to, also where that does not exist yet.
func symlinkTarget(path string) string {
	for range 40 {
		target, err := os.Readlink(path)
		if err != nil {
			return path
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		path = target
	}
	return path
}

// taskRunner runs a program. A test gives one that writes down what it was asked for.
type taskRunner interface {
	Run(name string, args ...string) error
}

type commandRunner struct{}

// Run includes what the program said in its error.
func (commandRunner) Run(name string, args ...string) error {
	output, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, bytes.TrimSpace(output))
	}
	return nil
}

// daemonLogs follows what this machine's daemon says.
func daemonLogs(ctx context.Context, out, errOut io.Writer) error {
	s, err := thisService()
	if err != nil {
		return err
	}
	command := s.logs(ctx)
	if command == nil {
		return fmt.Errorf("daemon logs are not supported on %s", runtime.GOOS)
	}
	command.Stdout, command.Stderr = out, errOut
	return command.Run()
}

// changeService starts, stops or restarts the daemon, and says that it is done once it answers.
func changeService(s service, verb string, answers func() bool, out io.Writer) error {
	if !s.installed() {
		return fmt.Errorf("no local Subrouter daemon installed; run '%s setup' first", programBase())
	}
	done, does := "started", s.start
	switch verb {
	case "stop":
		done, does, answers = "stopped", s.stop, func() bool { return true }
	case "restart":
		done, does = "restarted", s.restart
	}
	if err := does(); err != nil {
		return fmt.Errorf("%s %s: %w", verb, s.describe(), err)
	}
	if !answers() {
		return fmt.Errorf("%s %s: the daemon does not answer. Why: %s daemon logs", verb, s.describe(), programBase())
	}
	fmt.Fprintf(out, "%s %s\n", done, s.describe())
	return nil
}

// runServerHealth prints whether the local daemon and the configured server each answer.
func runServerHealth(ctx context.Context, out io.Writer) error {
	client := fallbackHTTPClient()
	local := localBaseURL()
	fmt.Fprintf(out, "%-40s %s\n", local, serverHealthLabel(ctx, client, local))
	configured, err := defaultCodexBaseURLForHealth()
	if err == nil && configured != "" && !sameEndpoint(configured, local) {
		fmt.Fprintf(out, "%-40s %s\n", configured, serverHealthLabel(ctx, client, configured))
	}
	return err
}

// serverHealthLabel asks one address. An https one is not asked from a process that cannot use macOS login services (PATCHES §47):
// the check of its certificate fails there, and UNREACHABLE would blame a server that nobody asked.
func serverHealthLabel(ctx context.Context, client *http.Client, baseURL string) string {
	if parsed, err := url.Parse(strings.TrimSpace(baseURL)); err == nil && strings.EqualFold(parsed.Scheme, "https") && loginSessionTrouble() != "" {
		return "not checked (no TLS from this shell)"
	}
	if serverHealthy(ctx, client, baseURL) {
		return "healthy"
	}
	return "UNREACHABLE"
}

// defaultCodexBaseURLForHealth is the configured server as it is configured, whether it answers or not.
func defaultCodexBaseURLForHealth() (string, error) {
	config, err := cloudModeConfig()
	if err != nil {
		return "", err
	}
	switch config.EffectiveCredentialSource() {
	case broker.CredentialSourceTeam, broker.CredentialSourceLocal:
		return localBaseURL(), nil
	case broker.CredentialSourceHosted:
		return codexBaseURLForServer(hostedServer(config))
	}
	return "", nil
}

// lookUntil asks every 200 ms, for as long as it takes and no longer than patience.
func lookUntil(patience time.Duration, done func() bool) bool {
	for end := time.Now().Add(patience); !done(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			return false
		}
	}
	return true
}

// refusedOptions are those of upstream's installers that did what a command of its own does now.
var refusedOptions = map[string]map[string]string{
	"install-systemd": {
		"admin-token":                "subrouter token mint <name> --role admin",
		"admin-token-stdin":          "subrouter token mint <name> --role admin",
		"account-import-token":       "subrouter token mint <name> --role import",
		"account-import-token-stdin": "subrouter token mint <name> --role import",
	},
	"install-daemon": {"addr": "sr config set listen <address>"},
}

// refuseOptions says it by the names alone: the value of one can be a token.
func refuseOptions(command string, args []string) error {
	for _, arg := range args {
		name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if now := refusedOptions[command][name]; now != "" && strings.HasPrefix(arg, "-") {
			return refusedCommand("`subrouter " + command + " --" + name + "` is gone. Now: " + now)
		}
	}
	return nil
}

package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/buildversion"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/storepath"
)

// sr setup takes a machine from the bare program to a real answer through it. It keeps no note of how far it came: it looks at the
// machine, lists what is missing, and does that after one Enter for the whole list, since questions one by one leave machines half
// done. So it can be stopped anywhere and run again. Two things hold throughout: nothing is written before the Enter, and no client is
// sent through Subrouter before it had an answer that way (clients.go).

// setupWaitTimeout bounds how long setup waits for the daemon to answer after starting it. A start takes seconds; anything slower is
// a failure.
const setupWaitTimeout = 15 * time.Second

// setupStdin is whoever can agree to the list, nil without a terminal. /dev/null and a pipe agree to nothing.
var setupStdin = func() io.Reader {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return nil
	}
	return os.Stdin
}

type setupOptions struct {
	only                                  string // the one client that a person named
	planOnly, yes, noConfig, noBackground bool
	noInstall, noLogin                    bool
	storage                               string
}

func parseSetup(args []string) (o setupOptions, err error) {
	var words []string
	for _, word := range args {
		if word == "claude" || word == "codex" {
			o.only = word
			continue
		}
		words = append(words, word)
	}
	flags := optionsOf("setup")
	flags.BoolVar(&o.planOnly, "plan", false, "")
	flags.BoolVar(&o.yes, "yes", false, "")
	flags.BoolVar(&o.noConfig, "no-config", false, "")
	flags.BoolVar(&o.noBackground, "no-background", false, "")
	flags.BoolVar(&o.noInstall, "no-install", false, "")
	flags.BoolVar(&o.noLogin, "no-login", false, "")
	flags.StringVar(&o.storage, "storage", "", "")
	err = parseFlagsNoPositionals(flags, words)
	return o, err
}

// setupStep is one line of the list, and what it does.
type setupStep struct {
	says string
	do   func(context.Context) error
}

type setup struct {
	r      srRunner
	o      setupOptions
	person io.Reader // who can agree and sign in, nil for nobody

	steps   []setupStep
	changes bool     // one of the steps does
	runs    bool     // this machine has a service already, whoever asks it
	server  *systemd // whose daemon answers here, where it is not this person's (serverHere)
	notes   []string // what stays as it is, and why
	here    *exec.Cmd
	ends    []string // what is said at the end
	failed  bool
}

func (r srRunner) setup(ctx context.Context, args []string) error {
	o, err := parseSetup(args)
	if err != nil {
		return err
	}
	if runtime.GOOS != "windows" && os.Geteuid() == 0 && os.Getenv("SUDO_USER") != "" {
		return errors.New("run it as yourself, without sudo: the daemon and the settings that it is for are yours. For a server of its own: sudo sr install-systemd")
	}
	s := &setup{r: r, o: o, notes: upstreamsUpdaters()}
	if !o.yes {
		s.person = setupStdin()
	}
	if err := s.look(ctx); err != nil {
		return err
	}
	if len(s.steps) == 0 {
		s.say(append(s.notes, s.ends...)...)
		return nil
	}
	fmt.Fprintln(r.out, "Subrouter will:")
	for _, step := range s.steps {
		fmt.Fprintln(r.out, "  - "+step.says)
	}
	s.say(s.notes...)
	switch {
	case o.planOnly:
		return nil
	case s.person == nil && !o.yes:
		fmt.Fprintln(r.out, "\nNothing was changed: there is no terminal here to agree at. With --yes it goes ahead.")
		return quietFailure{what: "sr setup", code: 1}
	case s.person != nil && s.changes:
		fmt.Fprint(r.out, "\nEnter to start, q to leave everything as it is: ")
		if line, err := bufio.NewReader(s.person).ReadString('\n'); err != nil || strings.TrimSpace(line) != "" {
			fmt.Fprintln(r.out, "\nNothing was changed.")
			return nil
		}
	}
	return s.apply(ctx)
}

func (s *setup) say(lines ...string) {
	for _, line := range lines {
		fmt.Fprintln(s.r.out, line)
	}
}

func (s *setup) apply(ctx context.Context) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	defer s.endHere()
	fmt.Fprintln(s.r.out)
	for _, step := range s.steps {
		if err := step.do(ctx); err != nil {
			return err
		}
	}
	s.say(s.ends...)
	if s.here != nil && !s.failed && ctx.Err() == nil {
		s.say("", "Subrouter runs in this terminal until you end it with Ctrl-C. The next time: "+s.word()+" setup --no-background")
		<-ctx.Done()
	}
	if s.failed {
		return quietFailure{what: "sr setup", code: 1}
	}
	return nil
}

// look finds what is missing, and writes nothing.
func (s *setup) look(ctx context.Context) error {
	path, err := broker.DefaultConfigPath()
	if err != nil {
		return err
	}
	cloud, err := broker.LoadConfig(path)
	if err != nil {
		return fmt.Errorf("%s cannot be used: %w. Nothing was changed. It is the login to cmux.com, and `%s logout` begins it anew", path, err, s.r.programOrSubrouter())
	}
	source, err := resolveSetupCredentialSource(cloud, s.o.storage)
	if err != nil {
		return err
	}
	if s.o.storage != "" && source != cloud.EffectiveCredentialSource() {
		if err := s.keepLoginsAt(path, cloud, source); err != nil {
			return err
		}
	}
	if err := s.lookAtDaemon(ctx); err != nil {
		return err
	}
	if s.o.noConfig {
		return nil
	}
	return s.lookAtClients(ctx, cloud, source)
}

// keepLoginsAt moves the logins' place, only when it was asked for by name: a login that was uploaded cannot be called back.
func (s *setup) keepLoginsAt(path string, cloud broker.Config, source broker.CredentialSource) error {
	save := func(context.Context) error {
		cloud.CredentialSource = source
		return saveCredentialSource(path, cloud)
	}
	switch {
	case source != broker.CredentialSourceHosted:
		if without, err := cloudModeConfig(); err == nil && without.CredentialSource == source {
			return nil // so it is without a file
		}
		s.add("keep logins on this computer alone", save)
		return nil
	case cloud.HostedReady():
		s.add("keep logins at cmux.com from now on, where you are signed in, and have it answer in their place", save)
		return nil
	case s.o.noLogin:
		return fmt.Errorf("--storage hosted needs a login at cmux.com, and --no-login leaves that to you: %s login. Nothing was changed", s.word())
	}
	s.add("sign in to cmux.com, which keeps the logins from then on and answers in their place", func(ctx context.Context) error {
		if s.person == nil {
			return fmt.Errorf("signing in to cmux.com needs a person at a terminal: %s login", s.word())
		}
		return s.r.cloudLogin(ctx, nil)
	})
	return nil
}

func (s *setup) add(says string, do func(context.Context) error) {
	s.steps, s.changes = append(s.steps, setupStep{says, do}), true
}

// lookAtDaemon has a daemon of this build answer: the one that does already, a service, or where nothing can run one, this terminal.
func (s *setup) lookAtDaemon(ctx context.Context) error {
	local, listen := localBaseURL(), config.DefaultListen
	if settings, _, _, err := config.Load(storepath.StateDir()); err != nil {
		return fmt.Errorf("%w. Correct it first. Nothing was changed", err)
	} else if settings.Listen != "" {
		listen = settings.Listen
	}
	report, says, _ := fetchSettings(s.r, ctx, false)
	answers, ours := serverHealthy(ctx, fallbackHTTPClient(), local), says && report.Version == buildversion.Version()
	service, noService := thisService()
	installed := noService == nil && service.installed()
	s.runs = installed
	switch {
	case answers && (s.o.noBackground || s.o.noInstall || installed && asServer(service) != nil):
		return nil // whoever keeps it running
	case ours && (!installed || isAsInstalled(service)):
		return nil
	case answers && !installed:
		return fmt.Errorf("another Subrouter answers at %s, and no service of yours runs it. End it, or give this one a port of its own: %s config set listen 127.0.0.1:31500. Nothing was changed", listen, s.r.programOrSubrouter())
	case !answers && !installed && tcpAnswers(listen):
		return fmt.Errorf("another program has the address %s. Give Subrouter one of its own: %s config set listen 127.0.0.1:31500, and then run this again. Nothing was changed", listen, s.r.programOrSubrouter())
	}
	if s.o.noInstall && !s.o.noBackground {
		if !installed {
			return fmt.Errorf("no Subrouter runs here in the background, and --no-install puts none in place. Without that word setup installs one, and with --no-background one runs in this terminal. Nothing was changed")
		}
		s.add("start "+service.describe()+" as it is installed", func(ctx context.Context) error {
			if err := service.start(); err != nil {
				return fmt.Errorf("start %s: %w", service.describe(), err)
			}
			return s.answers(ctx, "")
		})
		return nil
	}
	why := errors.New("as you asked")
	if !s.o.noBackground {
		if why = noService; why == nil {
			service, _ = personsService()
			why = service.refusal()
		}
		if why == nil {
			does := "run in the background from now on (" + service.describe() + ")"
			if answers || installed {
				does = "replace what runs in the background now, " + cmp.Or(report.Version, "an older build") + ", with " + buildversion.Version()
				if answers && !isAsInstalled(service) { // else an update cuts nothing (runService)
					does += ". Its service has to start anew: answers that are under way end first, and until then, some minutes at most, nobody is served"
				}
			}
			s.add(does, func(ctx context.Context) error { return s.runService(ctx, service) })
			return nil
		} else if s.person == nil {
			return fmt.Errorf("nothing can run Subrouter in the background here: %w. Start it yourself and leave it running: subrouter serve. Then run this again. Nothing was changed", why)
		}
	}
	s.add(fmt.Sprintf("run in this terminal, for as long as it is open (%v)", why), s.runHere)
	return nil
}

func (s *setup) runService(ctx context.Context, service service) error {
	// A closed window or a Ctrl-C ends setup before this or after it, and not while no daemon runs.
	signal.Ignore(syscall.SIGHUP)
	defer signal.Reset(syscall.SIGHUP)
	if own, _ := os.Executable(); own != "" && service.installed() && isAsInstalled(service) {
		if report, says, _ := fetchSettings(s.r, ctx, false); says && report.Supervisor != "" {
			return s.r.updateHere(ctx, wantedBuild{from: own}) // cuts no answer, as a restart would
		}
	}
	if err := install(service, installation{start: true, warnOfNames: true, out: s.r.out, errOut: s.r.errOut}); err != nil {
		return err
	}
	return s.answers(ctx, "")
}

// answers waits until this build answers.
func (s *setup) answers(ctx context.Context, log string) error {
	if !waitForHealth(ctx, localBaseURL(), setupWaitTimeout) {
		return fmt.Errorf("the daemon does not answer at %s within %s. Why: %s", localBaseURL(), setupWaitTimeout, cmp.Or(log, s.word()+" daemon logs"))
	}
	s.say("Subrouter runs at " + codexProxyRootURL(localBaseURL()) + ".")
	return nil
}

// runHere starts the daemon as a child of this terminal.
func (s *setup) runHere(ctx context.Context) error {
	if err := placesIn(storepath.StateDir()).beginTelling(s.r.out); err != nil {
		return err
	}
	own, err := os.Executable()
	if err != nil {
		return err
	}
	path := filepath.Join(storepath.StateDir(), "logs", "serve.log")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	log, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	s.here = exec.Command(own, "serve")
	s.here.Stdout, s.here.Stderr = log, log
	if err := s.here.Start(); err != nil {
		s.here = nil
		return err
	}
	return s.answers(ctx, path)
}

func (s *setup) endHere() {
	if s.here != nil {
		_ = s.here.Process.Signal(os.Interrupt)
		_ = s.here.Wait()
	}
}

// word is what a person types for sr here: the name alone where a shell finds this program by it.
func (s *setup) word() string {
	own, _ := os.Executable()
	if path, err := exec.LookPath("sr"); err == nil && isSubrouterBinary(symlinkTarget(path)) {
		return "sr"
	}
	folders := []string{filepath.Dir(own)}
	if service, err := personsService(); err == nil {
		folders = append(folders, namesFolder(service))
	}
	for _, folder := range folders {
		if sr := filepath.Join(folder, "sr"); isSubrouterBinary(symlinkTarget(sr)) {
			return sr
		}
	}
	return own
}

// resolveSetupCredentialSource is where a setup run keeps logins. What was asked for by name wins, a machine that recorded a place keeps
// it, and one that was never set up keeps its logins on itself: no command can call an uploaded one back.
func resolveSetupCredentialSource(config broker.Config, storage string) (broker.CredentialSource, error) {
	if strings.TrimSpace(storage) != "" {
		return parseCredentialSource(storage, false)
	}
	if config.CredentialSource == "" && !config.Ready() {
		return broker.CredentialSourceLocal, nil
	}
	return config.EffectiveCredentialSource(), nil
}

// waitForHealth polls a base URL until it answers or the deadline passes.
func waitForHealth(ctx context.Context, baseURL string, timeout time.Duration) bool {
	client := fallbackHTTPClient()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if serverHealthy(ctx, client, baseURL) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(250 * time.Millisecond):
		}
	}
	return false
}

// daemonArmedRemotePeers is how many boxes the running daemon uses, by its own word: one that is down now counts, as an account does
// that is spent now. A daemon that does not answer has none.
func daemonArmedRemotePeers(ctx context.Context, store accounts.CodexStore) int {
	ctx, cancel := context.WithTimeout(ctx, boxesPageBudget)
	defer cancel()
	peers, available, err := fetchLocalPeerView(srRunner{store: store}, ctx)
	if err != nil || !available {
		return 0
	}
	return len(peers)
}

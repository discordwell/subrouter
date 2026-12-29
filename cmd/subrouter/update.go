package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/proxy"
)

// sr update puts another build in the place of the one that this machine's daemon runs. The supervisor starts a worker of it beside
// the one that serves, and that one ends its answers. A build that does not come up, that lost what the one before had, or that does
// not serve its clients is taken back at once. No service manager is asked for anything, so it works from ssh too.
func (r srRunner) update(ctx context.Context, args []string) error {
	from := "latest"
	switch {
	case len(args) == 3 && args[0] == "--on":
		return updateOn(ctx, args[1], args[2], r.out, r.errOut)
	case len(args) == 1 && !strings.HasPrefix(args[0], "-"):
		from = args[0]
	case len(args) > 0:
		return r.usageError("update")
	}
	if from == "latest" || releaseName.MatchString(from) { // a download needs TLS, and all else is a file and the supervisor
		if err := refuseInUnusableLoginSession(r.programOrSubrouter(), "update "+from); err != nil {
			return err
		}
	}
	err := r.updateFrom(ctx, from)
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("only root and the daemon's own user may do this: sudo %s update %s (%w)", r.programOrSubrouter(), strings.Join(args, " "), err)
	}
	return err
}

func (r srRunner) updateFrom(ctx context.Context, from string) error {
	before, answers, err := fetchSettings(r, ctx, false)
	switch {
	case errors.Is(err, fs.ErrPermission):
		return err
	case err != nil:
		return r.noDaemonPage(err)
	case !answers || before.Accounts == nil:
		return errors.New("this machine's daemon is of a build from before sr update. Update it once more in the way that you did until now")
	case before.Untold != "":
		return errors.New("the supervisor of this daemon cannot be asked for anything: " + before.Untold)
	case before.Supervisor == "":
		return errors.New("this daemon runs without a supervisor, so an update would cut the agents that are at work. Install the new build in the way that you installed this one")
	}
	if from == "latest" {
		if from, err = newestRelease(ctx); err != nil {
			return err
		}
		if !newer(from, before.Version) { // for a build from source each release may be a step back
			fmt.Fprintf(r.out, "Nothing newer: %s serves, and the newest release is %s. To run that one all the same: %s update %[2]s\n", before.Version, from, r.programOrSubrouter())
			return nil
		}
	}
	if releaseName.MatchString(from) { // before the lock, since it can take long
		dir, err := os.MkdirTemp("", "subrouter-release-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		if from, err = download(ctx, from, dir); err != nil {
			return err
		}
	}
	u := update{r: r, before: before}
	now, err := u.supervisorSays(ctx)
	if err != nil {
		return fmt.Errorf("the supervisor does not say what it runs: %w", err)
	}
	u.program = cmp.Or(now.Starts, before.Program)
	return u.run(ctx, from)
}

// update is one run of sr update. Beside the program are .previous, a build to go back to, and for the seconds of a change .new, the
// one that comes, and .back, the one that goes.
type update struct {
	r       srRunner
	program string               // the file that the supervisor starts
	before  proxy.SettingsReport // what the daemon said of itself
	now     supervisorStatus     // and what its supervisor says
	running string               // the build that serves (identityOfFile)
}

var (
	errNoPrevious  = errors.New("no build from before is kept here")
	errStartedAnew = errors.New("the service was started anew meanwhile, with the build before. The same command again tries this one once more")
)

func (u update) staged() string   { return u.program + ".new" }
func (u update) back() string     { return u.program + ".back" }
func (u update) previous() string { return u.program + ".previous" }

func (u update) run(ctx context.Context, from string) error {
	lock, err := u.lock(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	now, err := u.supervisorSays(ctx) // now, since another update may just have ended
	if err != nil {
		return err
	}
	u.now, u.running = now, now.build
	if err := u.endAnother(); err != nil {
		return err
	}
	defer u.unstage(ctx)
	if err := u.stage(ctx, from); err != nil {
		return err
	}
	version, build := versionOf(ctx, u.staged()), identityOfFile(u.staged())
	if version == "" || build == "" {
		return errors.New("that build does not run on this machine")
	}
	if build == u.running && build == identityOfFile(u.program) {
		u.nothingChanged(version)
		return nil
	}
	// From here on it ends by itself, whatever becomes of the shell or the connection that it was started from.
	signal.Ignore(syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGPIPE)
	said, err := u.replace(ctx, version, build, from == "previous")
	if err != nil {
		return err
	}
	fmt.Fprintf(u.r.out, "%s. Back to %s: %s update previous\n", said, versionOf(ctx, u.previous()), u.r.programOrSubrouter())
	return nil
}

// nothingChanged is the answer for a build that serves already, with what its trial shows as long as that has shown nothing good.
func (u update) nothingChanged(version string) {
	said := version + " serves already. Nothing changed"
	if on := u.now.Trial; on != nil && !on.Good {
		said += ". " + on.Says
	}
	fmt.Fprintln(u.r.out, said)
}

// lock waits for an update that runs: the line broke perhaps, and the same command was given again.
func (u update) lock(ctx context.Context) (*fsutil.Lock, error) {
	for began, told := time.Now(), false; ; time.Sleep(250 * time.Millisecond) {
		lock, err := fsutil.TryLockFile(filepath.Join(filepath.Dir(u.program), "."+filepath.Base(u.program)+".update"))
		if !errors.Is(err, fsutil.ErrLockHeld) {
			return lock, err
		}
		if ctx.Err() != nil || time.Since(began) > 5*time.Minute {
			return nil, errors.New("another update is running")
		}
		if !told {
			fmt.Fprintln(u.r.out, "Another update is running. This one waits for its end")
		}
		told = true
	}
}

// endAnother ends an update that was killed. Did its build come to serve, then the names are given out as if it had gone on. Did it
// not, then the old build gets the program's name again, or the next worker would be one that nobody has looked at.
func (u update) endAnother() error {
	if u.now.Starts != "" && u.now.Worker.File == fileID(u.staged()) {
		return u.name(false)
	}
	switch identityOfFile(u.back()) {
	case "":
		return nil
	case u.running:
		return moveOver(u.back(), u.program)
	}
	return moveOver(u.back(), u.previous())
}

// stage puts the wanted build beside the program, ready to be started.
func (u update) stage(ctx context.Context, from string) error {
	if from == "previous" {
		if _, err := os.Stat(u.previous()); errors.Is(err, os.ErrNotExist) {
			return errNoPrevious
		}
		return linkOver(u.previous(), u.staged())
	}
	source, err := os.Open(from)
	if err != nil {
		return err
	}
	defer source.Close()
	if err := writeProgram(u.staged(), source); err != nil || runtime.GOOS != "darwin" {
		return err
	}
	// The Keychain and launchd know the program by this name, and macOS starts nothing whose signature is stale.
	if said, err := exec.CommandContext(ctx, "/usr/bin/codesign", "-f", "-s", "-", "-i", "subrouter", u.staged()).CombinedOutput(); err != nil {
		return fmt.Errorf("sign the build: %w: %s", err, bytes.TrimSpace(said))
	}
	return nil
}

// unstage takes the staged build away, unless it serves without the program's name: it may be the only one here that starts, and the
// next update gives it the name.
func (u update) unstage(ctx context.Context) {
	if now, err := u.supervisorSays(ctx); u.now.Starts == "" || err == nil && now.Worker.File != fileID(u.staged()) {
		_ = os.Remove(u.staged())
	}
}

// name gives the staged build, which serves, the program's name. .previous is the last build that served for an hour, or the one
// before where there is no other, or where it was the build that comes now.
func (u update) name(back bool) error {
	program, previous := fileID(u.program), fileID(u.previous())
	if u.now.Worker.File != previous && (back || previous == "" || u.now.Held == program) {
		if err := linkOver(u.program, u.previous()); err != nil {
			return fmt.Errorf("the new build serves, but the one before could not be kept: %w", err)
		}
	}
	return moveOver(u.staged(), u.program)
}

// replace has the staged build serve, looks at it, and only then gives out the names. So one that is no good never has the program's.
func (u update) replace(ctx context.Context, version, build string, back bool) (said string, err error) {
	if u.now.Starts == "" {
		return u.replaceByName(ctx, version, build, back)
	}
	said, why := u.try(ctx, u.staged(), version, build, back)
	if why == nil {
		return said, u.name(back || build == identityOfFile(u.previous()))
	}
	old := identityOfFile(u.program)
	if u.now.Worker.File == fileID(u.previous()) {
		old = u.running // the program was refused, and the build before it runs
	}
	return "", u.goBack(ctx, why, old)
}

// try has a worker of a build serve, looks at it, and waits for what its clients make of it. The file is "" for the one that has the
// program's name.
func (u update) try(ctx context.Context, file, version, build string, back bool) (said string, err error) {
	public := u.publicAccounts(ctx)
	if err := u.start(ctx, file, build); err != nil {
		return "", err
	}
	accounts, err := u.look(ctx, public, back)
	if err != nil {
		if now, wrong := u.supervisorSays(ctx); wrong == nil && u.startedAnew(now) { // so what it saw was no build's doing
			err = errStartedAnew
		}
		return "", err
	}
	return u.verdict(ctx, build, fmt.Sprintf("%s serves now%s. Before: %s. In the next minute its clients show whether it is good\n", version, accounts, u.before.Version))
}

// verdict is what became of the build that serves in its first minute. Its supervisor judges it, or this does under one from before.
// serves is for the person who waits.
func (u update) verdict(ctx context.Context, build, serves string) (said string, err error) {
	mine := trial{before: u.before, served: proxy.ServedBy(u.before.Callers, nil), began: time.Now()}
	why, first, staged := errors.New("nobody can say whether it serves its clients"), 0, fileID(u.staged())
	for ; time.Since(mine.began) < trialMost+lookFor; time.Sleep(250 * time.Millisecond) {
		now, err := u.supervisorSays(ctx)
		for _, one := range now.Refused {
			if one.File != "" && one.File == staged {
				return "", errors.New(one.Why)
			}
		}
		if err != nil {
			why = err
			continue
		}
		if first == 0 {
			first = now.Worker.PID
			fmt.Fprint(u.r.out, serves)
		}
		switch {
		case u.startedAnew(now):
			return "", errStartedAnew
		case now.build != build:
			return "", errors.New("its worker ended, and another build has its place")
		case now.Trial != nil && now.Trial.Over:
			return now.Trial.Says, nil
		case now.Trial != nil:
			continue
		case now.Worker.PID != first:
			return "", fmt.Errorf("after %s its worker ended", time.Since(mine.began).Round(time.Second))
		}
		page, _, err := fetchSettings(u.r, ctx, false)
		if err != nil || page.PID != now.Worker.PID && page.PID != 0 {
			continue
		}
		if err := mine.judge(page, time.Now()); err != nil {
			return "", err
		}
		if now := time.Now(); mine.good(now) || now.Sub(mine.began) >= trialMost {
			return mine.words(now), nil
		}
	}
	return "", why
}

// goBack has the build that ran serve again, where another one does, and says how all that went. A program that does not even run as a
// command would be the end of the next start of the service, so then the new build has its name, no good as it is.
func (u update) goBack(ctx context.Context, why error, old string) (err error) {
	if now, asked := u.supervisorSays(ctx); asked != nil || now.build != u.running {
		err = u.start(ctx, "", old)
	}
	if err != nil && u.now.Starts != "" && versionOf(ctx, u.program) == "" {
		if now, asked := u.supervisorSays(ctx); asked == nil && now.Worker.File == fileID(u.staged()) {
			return fmt.Errorf("the new build is no good (%w), and serves all the same, since %s does not run any more: %w", why, u.program, errors.Join(err, moveOver(u.staged(), u.program)))
		}
	}
	if err != nil {
		return fmt.Errorf("the new build is no good (%w), and going back to %s failed too: %w. To try that again: %s update %s",
			why, u.before.Version, err, u.r.programOrSubrouter(), u.program)
	}
	return fmt.Errorf("nothing changed, %s still serves: %w", u.before.Version, why)
}

// replaceByName is for a supervisor from before 2026-12-27, which starts what has the program's name and nothing else. So the staged
// build has that name first, and the one that ran gets it back if need be.
func (u update) replaceByName(ctx context.Context, version, build string, back bool) (said string, err error) {
	if err := linkOver(u.program, u.back()); err != nil {
		return "", err
	}
	if err := os.Rename(u.staged(), u.program); err != nil {
		return "", errors.Join(err, os.Remove(u.back()))
	}
	old := identityOfFile(u.back())
	said, why := u.try(ctx, "", version, build, back)
	if why == nil && old == build { // the file was that build already, and only the worker was not
		return said, os.Remove(u.back())
	}
	if why == nil {
		if err := moveOver(u.back(), u.previous()); err != nil {
			return "", fmt.Errorf("the new build serves, but the one before could not be kept: %w", err)
		}
		return said, nil
	}
	return "", u.goBack(ctx, errors.Join(why, moveOver(u.back(), u.program)), old)
}

// start asks for a new worker of the build at file, or of the one that has the program's name. Whether it came is read from what the
// supervisor runs then: an answer can be lost.
func (u update) start(ctx context.Context, file, build string) error {
	var what any
	if file != "" {
		what = map[string]string{"start": file} // workerLaunch
	} else if u.now.PID != 0 {
		what = map[string]bool{"back": true} // a supervisor from before goes back without a word
	}
	asked := askSupervisor(ctx, u.before.Supervisor, http.MethodPost, "upgrade", what, nil)
	now, err := u.supervisorSays(ctx)
	if lost := new(url.Error); err == nil && now.build != build && errors.As(asked, &lost) { // it was just changing its own build
		asked = askSupervisor(ctx, u.before.Supervisor, http.MethodPost, "upgrade", what, nil)
		now, err = u.supervisorSays(ctx)
	}
	switch {
	case err == nil && now.build == build:
		return nil
	case err == nil && u.startedAnew(now):
		return errStartedAnew
	case asked == nil && err == nil:
		asked = errors.New("the supervisor runs another build")
	}
	return errors.Join(asked, err)
}

// supervisorStatus is what every supervisor since 2026-11-22 says of itself.
type supervisorStatus struct {
	Worker struct {
		PID  int    `json:"pid"`
		File string `json:"file"` // fileID, as Held is
	} `json:"active_worker"`
	// Those of one that can start any file: the program, the build that served for an hour, and what a person should know.
	Starts  string         `json:"starts"`
	Held    string         `json:"held"`
	Says    []string       `json:"says"`
	Trial   *trialReport   `json:"trial"`   // of the build that came last, where the supervisor judges it
	Refused []refusedBuild `json:"refused"` // those that it took back
	PID     int            `json:"pid"`     // its own
	build   string         // the program of that worker (identityOfFile)
}

// startedAnew: this is another supervisor than at the start. One from before does not say which process it is.
func (u update) startedAnew(now supervisorStatus) bool {
	return u.now.PID != 0 && now.PID != u.now.PID
}

// supervisorSays asks the supervisor which process serves, and the kernel which program that is. The supervisor names the program
// too, but for two of some twenty thousand workers on GitHub's machines it named none, and why is not known. For a moment it answers
// nobody, as when it goes on in a new build, so it is asked for up to five seconds.
func (u update) supervisorSays(ctx context.Context) (now supervisorStatus, err error) {
	now, err = u.supervisorSaysNow(ctx)
	for try := 0; err != nil && try < 20; try++ {
		time.Sleep(250 * time.Millisecond)
		now, err = u.supervisorSaysNow(ctx)
	}
	return now, err
}

func (u update) supervisorSaysNow(ctx context.Context) (now supervisorStatus, err error) {
	if err = askSupervisor(ctx, u.before.Supervisor, http.MethodGet, "supervisor-status", nil, &now); err != nil {
		return now, err
	}
	program, err := executableIdentityForProcess(now.Worker.PID)
	if err != nil {
		return now, fmt.Errorf("the worker is just being replaced: %w", err)
	}
	now.build = program.Value
	return now, nil
}

// lookFor is how long the new worker has until it answers on control.sock. It takes the path within seconds, but one that is not
// ready waits for the old one to let go of it.
const lookFor = 30 * time.Second

// look asks the build that serves now for what a broken one loses. public is what the public address said before (publicAccounts).
// A build that goesBack may be too old to say how many accounts it has.
func (u update) look(ctx context.Context, public error, goesBack bool) (accounts string, err error) {
	for deadline := time.Now().Add(lookFor); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		now, _, err := fetchSettings(u.r, ctx, false)
		serves, wrong := u.supervisorSays(ctx)
		switch {
		case err != nil || wrong != nil || now.PID != serves.Worker.PID && now.PID != 0: // a build from before sr update names no process
			continue
		case now.Untold != "": // with the flags of its service this build would not start
			return "", errors.New("it could not be the supervisor of this machine: " + now.Untold)
		case now.Accounts == nil && !goesBack:
			return "", errors.New("it is from before sr update, and does not say how many accounts it has")
		case now.Accounts != nil && *now.Accounts < *u.before.Accounts:
			return "", fmt.Errorf("it has %d accounts, and the one before had %d", *now.Accounts, *u.before.Accounts)
		case now.Accounts != nil:
			accounts = fmt.Sprintf(", with %d accounts", *now.Accounts)
		}
		after := update{before: now}.publicAccounts(ctx)
		if after != nil && after != public && now.Settings.PublicListen == u.before.Settings.PublicListen {
			return "", after
		}
		return accounts, nil
	}
	return "", errors.New("it does not answer on control.sock")
}

var (
	errPublicAccounts = errors.New("it lists the accounts at the public address for anybody, with no token")
	errPublicSilent   = errors.New("it does not answer at the public address")
)

// publicAccounts asks the public address, if there is one, for the accounts and shows no token. An answer that refuses them is
// nil (PATCHES section 43.1).
func (u update) publicAccounts(ctx context.Context) error {
	address := u.before.Settings.PublicListen
	if address == "" {
		return nil
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, // nothing is told to it, and nothing it says is believed but a no
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", address)
		},
	}}
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://subrouter/_subrouter/accounts", nil)
	response, err := client.Do(request)
	if err != nil {
		return errPublicSilent
	}
	_ = response.Body.Close()
	if response.StatusCode == http.StatusOK {
		return errPublicAccounts
	}
	return nil
}

// dialSupervisor is a variable for a test in which minutes pass.
var dialSupervisor = func(ctx context.Context, socket string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "unix", socket)
}

// supervisorWithoutDaemon is what this machine's supervisor has to say while no daemon answers that could name it.
func supervisorWithoutDaemon() []string {
	ctx, cancel := context.WithTimeout(context.Background(), lastFiguresBudget)
	defer cancel()
	for _, folder := range daemonFolders(os.Getenv) {
		var known struct{ Control string }
		var now supervisorStatus
		raw, _ := os.ReadFile(filepath.Join(folder, buildsFile))
		if json.Unmarshal(raw, &known) == nil && known.Control != "" && askSupervisor(ctx, known.Control, http.MethodGet, "supervisor-status", nil, &now) == nil {
			return now.Says
		}
	}
	return nil
}

func askSupervisor(ctx context.Context, socket, method, page string, what, into any) error {
	client := &http.Client{
		Timeout: 10 * time.Minute, // two changes of worker one after the other, each of which waits minutes for its worker
		Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialSupervisor(ctx, socket)
		}},
	}
	var body []byte
	if what != nil {
		body, _ = json.Marshal(what)
	}
	request, _ := http.NewRequestWithContext(ctx, method, "http://supervisor/_subrouter/"+page, bytes.NewReader(body))
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	said, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode != http.StatusOK {
		return errors.New(strings.TrimSpace(string(said)))
	}
	if err == nil && into != nil {
		err = json.Unmarshal(said, into)
	}
	return err
}

// updateOn brings a build to another machine and runs its own sr update there. One that arrives cut short is not run.
func updateOn(ctx context.Context, host, file string, out, errOut io.Writer) error {
	if strings.HasPrefix(host, "-") || strings.ContainsAny(host, " \t") {
		return fmt.Errorf("%q is no ssh destination", host)
	}
	build, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	// On a Mac the daemon is the person's own, elsewhere a service whose program belongs to root.
	there := fmt.Sprintf(`set -e; d=$(mktemp -d); trap 'rm -rf "$d"' EXIT; cat > "$d/subrouter"; [ $(wc -c < "$d/subrouter") -eq %d ] || { echo "the build arrived cut short" >&2; exit 1; }; chmod 755 "$d/subrouter"
case $(uname) in Darwin) ;; *) [ $(id -u) = 0 ] || sudo=sudo;; esac; $sudo "$d/subrouter" update "$d/subrouter"`, len(build))
	command := exec.CommandContext(ctx, "ssh", "--", host, there)
	command.Stdin, command.Stdout, command.Stderr = bytes.NewReader(build), out, errOut
	if err := command.Run(); err != nil {
		return fmt.Errorf("on %s: %w", host, err)
	}
	return nil
}

func writeProgram(path string, from io.Reader) error {
	_ = os.Remove(path) // never written over: a process may run it
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	_, err = io.Copy(file, from)
	// Chmod, since the service of a box is not root, whose umask may keep others out.
	return errors.Join(err, file.Chmod(0o755), file.Sync(), file.Close())
}

// linkOver gives the file at from a second name, and takes that name from whatever had it.
func linkOver(from, to string) error {
	_ = os.Remove(to + ".link")
	if err := os.Link(from, to+".link"); err != nil {
		return err
	}
	return moveOver(to+".link", to)
}

// moveOver is a rename that leaves no second name: rename(2) does nothing when both are names of one file.
func moveOver(from, to string) error {
	err := os.Rename(from, to)
	if err == nil {
		_ = os.Remove(from)
	}
	return err
}

var versionLine = regexp.MustCompile(`^\S+ (\S+) \(commit ([^,\s]+),`)

// versionOf is what the build at path calls itself, in the words of buildversion.Version, or "" when it does not run here.
func versionOf(ctx context.Context, path string) string {
	ctx, cancel := context.WithTimeout(ctx, time.Minute) // macOS looks at a new program for seconds before it starts it
	defer cancel()
	said, err := exec.CommandContext(ctx, path, "version").Output()
	words := versionLine.FindSubmatch(said)
	if err != nil || words == nil {
		return ""
	}
	if version, commit := string(words[1]), string(words[2]); version != "devel" || commit == "unknown" {
		return version
	} else {
		return version + "+" + commit
	}
}

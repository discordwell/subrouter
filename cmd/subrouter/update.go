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
	"slices"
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
	if slices.Contains(args, "--auto") {
		words := slices.DeleteFunc(slices.Clone(args), func(word string) bool { return word == "--yes" || word == "-y" })
		off := slices.Equal(words, []string{"--auto", "off"})
		if !off && len(words) != 1 {
			return r.usageError("update")
		}
		if err := refuseInUnusableLoginSession(r.programOrSubrouter(), "update --auto"); err != nil {
			return err
		}
		return r.asRoot(r.auto(ctx, off), words)
	}
	// Upstream's options are the words that they stand for: --version V is V, and --yes answers what --everywhere asks. sr rollback
	// has --to V and --list, which says what there is to go back to.
	var plain []string
	for i, word := range args {
		if (word == "--version" || word == "--to") && i == len(args)-1 {
			return r.usageError("update")
		}
		if !slices.Contains([]string{"--check", "--version", "--to", "--yes", "-y"}, word) {
			word = strings.TrimPrefix(strings.TrimPrefix(word, "--version="), "--to=")
			plain = append(plain, map[bool]string{true: askName, false: word}[word == "--list"])
		}
	}
	to, words := "", plain
	switch {
	case len(plain) > 2 && plain[0] == "--on" && plain[2] != "latest":
		to, words = plain[1], plain[2:]
	case len(plain) > 0 && plain[0] == everywhere:
		to, words = everywhere, plain[1:]
	}
	from, name := "latest", ""
	switch {
	case len(words) == 1 && !strings.HasPrefix(words[0], "-"):
		from = words[0]
	case len(words) == 2 && words[0] == "previous" && (previousName.MatchString(words[1]) || to == "" && (words[1] == askName || typedVersion.MatchString(words[1]))):
		from, name = words[0], words[1]
	case len(words) > 0:
		return r.usageError("update")
	}
	if to == everywhere && from != "latest" && from != "previous" && !isKept(from) {
		return fmt.Errorf("%s is no build that each machine can fetch: a release, main, a commit, or previous", from)
	}
	if from == "latest" || isKept(from) { // a download needs TLS, and all else is a file, ssh and the supervisor
		if err := refuseInUnusableLoginSession(r.programOrSubrouter(), strings.Join(append([]string{"update"}, args...), " ")); err != nil {
			return err
		}
	}
	if slices.Contains(args, "--check") {
		if to != "" || from != "latest" && !isKept(from) {
			return r.usageError("update")
		}
		return r.asRoot(r.checkUpdate(ctx, from), args)
	}
	if from == "latest" {
		before, err := r.updatable(ctx)
		if err == nil {
			from, err = newestRelease(ctx)
		}
		if err != nil {
			return r.asRoot(err, args)
		}
		if !newer(from, before.Version) { // for a build from source each release may be a step back
			fmt.Fprintf(r.out, "Nothing newer: %s serves, and the newest release is %s. To run that one all the same: %s update %s\n",
				before.Version, from, r.programOrSubrouter(), strings.TrimSpace(to+" "+from))
			return nil
		}
	}
	wanted, err := wantedBuild{from: from, name: name, others: slices.Contains(args, "--yes") || slices.Contains(args, "-y")}, error(nil)
	if isKept(from) {
		if wanted.kept, err = findBuild(ctx, from, r.out); err != nil {
			return err
		}
	}
	switch to {
	case "":
		return r.asRoot(r.updateHere(ctx, wanted), args)
	case everywhere:
		return r.updateEverywhere(ctx, wanted)
	}
	return updateOn(ctx, to, wanted, r.out, r.errOut)
}

// checkUpdate says which build is installed, which one serves and which there is, in upstream's words, and changes nothing.
func (r srRunner) checkUpdate(ctx context.Context, from string) error {
	page, _, err := fetchSettings(r, ctx, false)
	if errors.Is(err, fs.ErrPermission) {
		return err
	}
	own, _ := os.Executable()
	program, there := cmp.Or(page.Program, own), &keptBuild{}
	if from == "latest" {
		there.name, err = newestRelease(ctx)
	} else {
		there, err = findBuild(ctx, from, r.out)
	}
	if err != nil {
		return err
	}
	installed, typed := versionOf(ctx, program), r.programOrSubrouter()+" update "+there.name
	says := "update available. To run it: " + typed
	if there.is(installed) && there.is(cmp.Or(page.Version, installed)) {
		says = "up to date"
	} else if from == "latest" && !there.is(installed) && !newer(there.name, installed) {
		says = "nothing newer. To run that one all the same: " + typed
	}
	if auto := autoHere().says(r.programOrSubrouter()); auto != "" {
		says = "by itself  " + auto + "\n" + says
	}
	fmt.Fprintf(r.out, "install    %s\ninstalled  %s\nrunning    %s\navailable  %s\n%s\n",
		program, installed, cmp.Or(page.Version, "no daemon answers here"), there.name, says)
	return nil
}

const everywhere = "--everywhere"

// wantedBuild is a word, a file, or a build that GitHub keeps.
type wantedBuild struct {
	from string
	kept *keptBuild
	name string // which build previous is (nameOf), or askName
	// others: with --everywhere, a machine that can't be reached does not keep the rest.
	others bool
	// byItself: nobody typed it (sr update --auto), so it waits for nobody and takes nobody's place.
	byItself bool
}

// askName has previous say its name and change nothing.
const askName = "--name"

var previousName = regexp.MustCompile(`^[\w.+-]+@[0-9a-f]{12}$`)

// typedVersion is a version alone, which a person may type for the name here: any build of that version has it.
var typedVersion = regexp.MustCompile(`^\w[\w.+-]*$`)

// nameOf names a build on every machine and for good, where previous is another one after each update: what it calls itself, and the
// first digits of what tells its file from others. A machine of another kind knows it by the first half alone.
func nameOf(ctx context.Context, path string) string {
	version, build := versionOf(ctx, path), identityOfFile(path)
	if version == "" || len(build) < 12 {
		return ""
	}
	return version + "@" + build[:12]
}

// isNamed is whether the build at path has that name, on a machine that has these two.
func isNamed(ctx context.Context, name, path, other string) bool {
	return isCalled(name, nameOf(ctx, path), nameOf(ctx, other))
}

// isCalled is whether a build with the name its is the one of that name, on a machine that has other beside it.
func isCalled(name, its, other string) bool {
	version, _, _ := strings.Cut(strings.TrimPrefix(name, "v"), "@") // a release calls itself 0.4.0
	return its == name || strings.HasPrefix(strings.TrimPrefix(its, "v"), version+"@") && other != name
}

func (r srRunner) asRoot(err error, args []string) error {
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("only root and the daemon's own user may do this: sudo %s update %s (%w)", r.programOrSubrouter(), strings.Join(args, " "), err)
	}
	return err
}

// updatable is what this machine's daemon says of itself, if it can be updated.
func (r srRunner) updatable(ctx context.Context) (before proxy.SettingsReport, err error) {
	before, answers, err := fetchSettings(r, ctx, false)
	switch {
	case errors.Is(err, fs.ErrPermission):
		return before, err
	case err != nil:
		return before, r.noDaemonPage(err)
	case !answers || before.Accounts == nil:
		return before, errors.New("this machine's daemon is of a build that cannot be updated so. Have it run this one, with all that it has: sr setup, and on a server sudo sr install-systemd")
	case before.Untold != "":
		return before, errors.New("the supervisor of this daemon cannot be asked for anything: " + before.Untold)
	case before.Supervisor == "":
		return before, errors.New("this daemon runs without a supervisor, so an update would cut the agents that are at work. Install the new build in the way that you installed this one")
	}
	return before, nil
}

// updateOf is an update of this machine, with what its daemon and its supervisor say, before anything is changed.
func (r srRunner) updateOf(ctx context.Context) (u update, now supervisorStatus, err error) {
	if u.before, err = r.updatable(ctx); err != nil {
		return u, now, err
	}
	u.r = r
	if now, err = u.supervisorSays(ctx); err != nil {
		return u, now, fmt.Errorf("the supervisor does not say what it runs: %w", err)
	}
	u.program = cmp.Or(now.Starts, u.before.Program)
	return u, now, nil
}

func (r srRunner) updateHere(ctx context.Context, wanted wantedBuild) error {
	u, now, err := r.updateOf(ctx)
	if err != nil {
		return err
	}
	before := u.before
	if wanted.byItself && !newer(wanted.from, before.Version) { // somebody was quicker
		return fmt.Errorf("%w: %s serves", errBusy, before.Version)
	}
	if wanted.name == askName {
		name := nameOf(ctx, u.previous())
		if name == "" {
			return errNoPrevious
		}
		fmt.Fprintln(r.out, name)
		return nil
	}
	if u.named, u.byItself = wanted.name, wanted.byItself; wanted.kept == nil {
		return u.run(ctx, wanted.from)
	}
	if wanted.kept.is(before.Version) && now.build == identityOfFile(u.program) {
		u.now = now
		u.nothingChanged(ctx, before.Version)
		return nil
	}
	dir, err := os.MkdirTemp("", "subrouter-build-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file, err := wanted.kept.download(ctx, dir) // before the lock, since it can take long
	if err != nil {
		return err
	}
	err = u.run(ctx, file)
	if auto := autoHere(); isNoGood(err) && releaseName.MatchString(wanted.kept.name) && (wanted.byItself || auto.installed()) {
		auto.fails(wanted.kept.name, err.Error())
	}
	return err
}

// update is one run of sr update. Beside the program are .previous, the build to go back to, .proven where that one was not through its
// trial (provenOf), and for the seconds of a change .new, the one that comes, and .back, the one that goes.
type update struct {
	r       srRunner
	program string               // the file that the supervisor starts
	before  proxy.SettingsReport // what the daemon said of itself
	now     supervisorStatus     // and what its supervisor says
	running string               // the build that serves (identityOfFile)
	named   string               // the only build that previous may be, or ""
	// byItself: nobody typed it, and it gives way to whoever did (sr update --auto).
	byItself bool
}

var (
	errNoPrevious  = errors.New("no build from before is kept here")
	errStartedAnew = errors.New("the service was started anew meanwhile, with the build before. The same command again tries this one once more")
	errRunsNot     = errors.New("that build does not run on this machine")
)

func (u update) staged() string   { return u.program + ".new" }
func (u update) back() string     { return u.program + ".back" }
func (u update) previous() string { return previousOf(u.program) }
func (u update) proven() string   { return provenOf(u.program) }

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
	if u.byItself && (now.onlyTries() || u.before.PID != 0 && now.Worker.PID != u.before.PID) {
		return fmt.Errorf("%w: another build came to serve meanwhile", errBusy)
	}
	if err := u.endAnother(); err != nil {
		return err
	}
	if u.named != "" {
		switch {
		case u.running == identityOfFile(u.program) && isNamed(ctx, u.named, u.program, u.previous()):
			u.nothingChanged(ctx, versionOf(ctx, u.program))
			return nil
		case !isNamed(ctx, u.named, u.previous(), u.program):
			return fmt.Errorf("the build before is %s here, and not %s. Nothing changed", cmp.Or(nameOf(ctx, u.previous()), "gone"), u.named)
		}
	}
	defer u.unstage(ctx)
	if err := u.stage(ctx, from); err != nil {
		return err
	}
	version, build := versionOf(ctx, u.staged()), identityOfFile(u.staged())
	if version == "" || build == "" {
		return errRunsNot
	}
	if build == u.running && build == identityOfFile(u.program) {
		u.nothingChanged(ctx, version)
		return nil
	}
	// From here on it ends by itself, whatever becomes of the shell or the connection that it was started from.
	signal.Ignore(syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGPIPE)
	ran, why := u.running == identityOfFile(u.program), u.failed(u.program)
	said, err := u.replace(ctx, version, build, from == "previous")
	if err != nil {
		return err
	}
	back := fmt.Sprintf("Back to %s: %s update previous", versionOf(ctx, u.previous()), u.r.programOrSubrouter())
	if ran && identityOfFile(u.previous()) != u.running {
		back += fmt.Sprintf(" (%s ran until now, and is not kept for that: %s)", u.before.Version, why)
	}
	if then := u.whatThen(said); then != "" {
		fmt.Fprintf(u.r.out, "%s\n%s\n", back, then)
	} else {
		fmt.Fprintf(u.r.out, "%s. %s\n", said, back)
	}
	return nil
}

// whatThen is the last line where nothing shows yet that the build serves, with what becomes of it, and "" for one that was judged.
func (u update) whatThen(said string) string {
	seen, goesOn, nothing := strings.Cut(said, nothingShows)
	if !nothing {
		return ""
	}
	if goesOn == "" { // the supervisor would have said that its trial does
		return seen + nothingShows + ". Its supervisor is of an older build, which judges none, so nobody goes on looking, and a bad build stays until somebody goes back"
	}
	status := u.r.programOrSubrouter() + " doctor"
	if os.Geteuid() == 0 { // nobody else may ask the supervisor of a service
		status = "sudo " + status
	}
	return seen + nothingShows + ". Its supervisor goes on looking, and takes it back if it is no good. Until somebody was served, `" + status + "` on the same machine says that nothing shows yet"
}

// nothingChanged is the answer for a build that serves already, with what its trial shows as long as that has shown nothing good.
// Under a supervisor that judges none, that is whether its daemon has given anybody an answer.
func (u update) nothingChanged(ctx context.Context, version string) {
	said, shows := version+" serves already. Nothing changed", ""
	if on := u.now.Trial; on != nil && !on.Good {
		shows = on.Says
	} else if u.now.Starts == "" {
		page, _, err := fetchSettings(u.r, ctx, false)
		if saw := proxy.Judge(page, nil, page, 0); err == nil && page.Callers != nil && !saw.Serves {
			shows = "Since it began it " + saw.Says + ". So " + nothingShows
		}
	}
	if then := u.whatThen(shows); then != "" {
		said += "\n" + then
	} else if shows != "" {
		said += ". " + shows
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
		if u.byItself {
			return nil, fmt.Errorf("%w: another update is running", errBusy)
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
	return putProgram(ctx, from, u.staged())
}

func putProgram(ctx context.Context, from, to string) error {
	source, err := os.Open(from)
	if err != nil {
		return err
	}
	defer source.Close()
	if err := writeProgram(to, source); err != nil || runtime.GOOS != "darwin" {
		return err
	}
	// The Keychain and launchd know the program by this name, and macOS starts nothing whose signature is stale.
	if said, err := exec.CommandContext(ctx, "/usr/bin/codesign", "-f", "-s", "-", "-i", "subrouter", to).CombinedOutput(); err != nil {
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

// failed is how the build at path was seen to fail, "" for one that nothing is known against, as under a supervisor from before that
// says nothing of it.
func (u update) failed(path string) string {
	return u.now.Failed[fileID(path)]
}

// name gives the staged build, which serves, the program's name. .previous is the build that ran before it, unless there is another and
// this one was seen to fail. On 2026-12-29 previous would have gone back by two builds, twice: a build had to have served for an hour
// first, and then the supervisor had to have said that its trial was over.
func (u update) name(back bool) error {
	kept := ""
	switch u.now.Worker.File {
	case fileID(u.previous()):
	case fileID(u.proven()):
		kept = u.proven()
	case fileID(u.program):
		if back || fileID(u.previous()) == "" || u.failed(u.program) == "" {
			kept = u.program
		}
	default: // somebody put the program there, or an update was killed, and nobody knows whether it ever ran
		if back || fileID(u.previous()) == "" {
			kept = u.program
		}
	}
	if kept != "" {
		if err := errors.Join(u.keepProven(kept), linkOver(kept, u.previous())); err != nil {
			return fmt.Errorf("the new build serves, but the one before could not be kept: %w", err)
		}
	}
	return moveOver(u.staged(), u.program)
}

// keepProven has a build here that was through its trial (provenOf), when next is about to be the one before.
func (u update) keepProven(next string) error {
	file := fileID(next)
	unproven := slices.Contains(u.now.Unproven, file) || u.now.Unproven == nil && u.now.Trial != nil && !u.now.Trial.Good
	switch had := fileID(u.previous()); {
	case !unproven && next != u.proven():
		_ = os.Remove(u.proven())
	case unproven && had != "" && had != fileID(u.staged()) && fileID(u.proven()) == "":
		return linkOver(u.previous(), u.proven())
	}
	return nil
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
	if runs := u.now.Worker.File; runs == fileID(u.previous()) || runs == fileID(u.proven()) {
		old = u.running // the program was refused, and one before it runs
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

// stillServes is in goBack's words, by which --everywhere knows them from another machine, and noGood in those for a machine that did
// not get its build back.
const (
	stillServes = " still serves: "
	noGood      = "the new build is no good"
)

// goBack has the build that ran serve again, where another one does, and says how all that went. A program that does not even run as a
// command would be the end of the next start of the service, so then the new build has its name, no good as it is.
func (u update) goBack(ctx context.Context, why error, old string) (err error) {
	if now, asked := u.supervisorSays(ctx); asked != nil || now.build != u.running {
		err = u.start(ctx, "", old)
	}
	if err != nil && u.now.Starts != "" && versionOf(ctx, u.program) == "" {
		if now, asked := u.supervisorSays(ctx); asked == nil && now.Worker.File == fileID(u.staged()) {
			return fmt.Errorf(noGood+" (%w), and serves all the same, since %s does not run any more: %w", why, u.program, errors.Join(err, moveOver(u.staged(), u.program)))
		}
	}
	if err != nil {
		return fmt.Errorf(noGood+" (%w), and going back to %s failed too: %w. To try that again: %s update %s",
			why, u.before.Version, err, u.r.programOrSubrouter(), u.program)
	}
	return fmt.Errorf("nothing changed, %s"+stillServes+"%w", u.before.Version, why)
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
		File string `json:"file"` // fileID
	} `json:"active_worker"`
	// Those of one that can start any file: the program, and what a person should know.
	Starts   string            `json:"starts"`
	Says     []string          `json:"says"`
	Trial    *trialReport      `json:"trial"`    // of the build that came last, where the supervisor judges it
	Refused  []refusedBuild    `json:"refused"`  // those that it took back
	Failed   map[string]string `json:"failed"`   // builds.Failed
	Unproven []string          `json:"unproven"` // whose trial is not over; one from before 2026-12-30 says neither
	PID      int               `json:"pid"`      // its own
	Version  string            `json:"version"`  // its own build
	build    string            // the program of that worker (identityOfFile)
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
	if err != nil {
		return ""
	}
	return versionIn(said)
}

func versionIn(said []byte) string {
	words := versionLine.FindSubmatch(said)
	if words == nil {
		return ""
	}
	if version, commit := string(words[1]), string(words[2]); version != "devel" || commit == "unknown" {
		return version
	} else {
		return version + "+" + commit
	}
}

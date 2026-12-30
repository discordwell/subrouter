package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

// releases is where this repository's builds are, and never upstream's (PATCHES section 107). A variable for tests.
var releases = "https://github.com/discordwell/subrouter/releases/"

// quietDownload ends a download of which no byte came for that long. A variable for tests.
var quietDownload = time.Minute

var releaseName = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)$`)

// trialName is a release's number with a word behind it, such as v0.3.0-rc.1: what comes before that release (scripts/release-notes.sh).
var trialName = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)-[0-9A-Za-z.-]+$`)

func newestRelease(ctx context.Context) (name string, err error) {
	err = triedAgain(ctx, func() error {
		page, err := get(ctx, http.MethodHead, releases+"latest")
		if err != nil {
			return err
		}
		defer page.Body.Close()
		name = path.Base(page.Request.URL.Path) // where GitHub sent this request on to
		return nil
	})
	return name, err
}

// newer is whether the first is a plain release number, and higher than the other or the release that the other one was a trial of.
func newer(release, than string) bool {
	a, b, trial := releaseName.FindStringSubmatch(release), releaseName.FindStringSubmatch(than), trialName.FindStringSubmatch(than)
	switch {
	case a != nil && trial != nil:
		return slices.Equal(a[1:], trial[1:]) || newer(release, strings.Join(trial[1:], "."))
	case a == nil || b == nil:
		return false
	}
	return slices.CompareFunc(a[1:], b[1:], func(x, y string) int { return cmp.Or(cmp.Compare(len(x), len(y)), cmp.Compare(x, y)) }) > 0
}

// keptBuild is a build that GitHub keeps: a release, or one of a commit on main (.github/workflows/builds.yml).
type keptBuild struct {
	name  string // v0.4.0, or the commit's first twelve digits
	at    string // the folder of its files
	files string // how they begin, up to the system's name
	sums  map[string]string
}

var (
	commitName = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
	sumsLine   = regexp.MustCompile(`(?m)^([0-9a-f]{64})  subrouter_[^_\s]+_(\w+)$`)
)

// branchIn is the commit of a branch, by the page with which git asks for them, or "". Beside main there are main-tested, the newest
// commit whose "Build, vet, test" is green, and main-red, the last one where it is not (.github/workflows/ci.yml).
func branchIn(refs, branch string) string {
	line := regexp.MustCompile(`([0-9a-f]{40}) refs/heads/` + branch + `\n`).FindStringSubmatch(refs)
	if line == nil {
		return ""
	}
	return line[1]
}

// isKept is whether a word names such a build, and no file.
func isKept(name string) bool {
	return name == "main" || releaseName.MatchString(name) || commitName.MatchString(name)
}

// How long the build of a commit that has just landed is waited for, and how often GitHub is asked. Variables for tests.
var buildTakes, buildAsked = 10 * time.Minute, 5 * time.Second

// findBuild reads the checksums of a build. The machine where the command is typed does that once, and names them to all others, so
// every machine runs the same bytes.
func findBuild(ctx context.Context, name string, out io.Writer) (*keptBuild, error) {
	build := &keptBuild{sums: map[string]string{}}
	patience := time.Duration(0)
	if number := strings.TrimPrefix(name, "v"); releaseName.MatchString(name) {
		build.name, build.at, build.files = "v"+number, releases+"download/v"+number+"/", "subrouter_"+number+"_"
	} else {
		refs, err := branches(ctx)
		if err != nil {
			return nil, err
		}
		if name == "main" {
			if name, refs, err = tested(ctx, refs, out); err != nil {
				return nil, err
			}
			patience = buildTakes
		} else if head := branchIn(refs, "main"); strings.HasPrefix(head, name) { // it may have landed a moment ago
			name, patience = head, buildTakes
		}
		if red := branchIn(refs, "main-red"); strings.HasPrefix(red, name) && branchIn(refs, "main-tested") != red {
			fmt.Fprintf(out, "The tests of %s are red. It is taken all the same, since it was named\n", red[:12])
		}
		commit := regexp.MustCompile(` refs/tags/build-(` + name[:min(len(name), 12)] + `[0-9a-f]*)\n`).FindStringSubmatch(refs)
		switch {
		case commit != nil:
			build.name = commit[1]
		case patience > 0:
			build.name = name[:12]
		default:
			return nil, fmt.Errorf("GitHub has no build of %s. It keeps those of the last commits of main, and the releases", name)
		}
		build.at, build.files = releases+"download/build-"+build.name+"/", "subrouter_devel_"
	}
	list, err := read(ctx, build.at+"SHA256SUMS")
	if err != nil && patience > 0 {
		fmt.Fprintf(out, "The build of %s is not there yet (%v). This waits for it\n", build.name, err)
	}
	for began := time.Now(); err != nil && ctx.Err() == nil && time.Since(began) < patience; {
		time.Sleep(buildAsked)
		list, err = read(ctx, build.at+"SHA256SUMS")
	}
	if err != nil {
		return nil, err
	}
	for _, line := range sumsLine.FindAllStringSubmatch(list, -1) {
		build.sums[line[2]] = line[1]
	}
	return build, nil
}

func branches(ctx context.Context) (string, error) {
	refs, err := read(ctx, strings.TrimSuffix(releases, "releases/")+"info/refs?service=git-upload-pack")
	if err == nil && branchIn(refs, "main") == "" {
		err = errors.New("GitHub names no main")
	}
	return refs, err
}

// tested is the newest commit of main whose tests are green, since nobody watches what is put on every machine. Those of a commit that
// has just landed are waited for.
func tested(ctx context.Context, refs string, out io.Writer) (commit, now string, err error) {
	began, told := time.Now(), false
	for {
		head, green, red := branchIn(refs, "main"), branchIn(refs, "main-tested"), branchIn(refs, "main-red")
		waits := head != green && head != red && time.Since(began) < buildTakes && ctx.Err() == nil
		switch {
		case waits && !told:
			told = true
			fmt.Fprintf(out, "The tests of %s, the newest commit, have not ended yet. This waits for them\n", head[:12])
		case waits:
		case green == "":
			return "", refs, fmt.Errorf("GitHub names no commit of main whose tests are green. To take the newest all the same, name it: %s", head[:12])
		case head != green:
			why := map[bool]string{true: "are red", false: "have still not ended"}[head == red]
			fmt.Fprintf(out, "The tests of %s, the newest commit, %s. So this takes %s, the newest whose tests are green\n", head[:12], why, green[:12])
			return green, refs, nil
		default:
			return green, refs, nil
		}
		time.Sleep(3 * buildAsked)
		if again, err := branches(ctx); err == nil {
			refs = again
		}
	}
}

// is says whether a daemon that calls itself version runs this build.
func (b *keptBuild) is(version string) bool {
	return "v"+strings.TrimPrefix(version, "v") == b.name || !strings.HasPrefix(b.name, "v") && strings.HasSuffix(version, b.name)
}

// download brings the file for this machine into dir.
func (b *keptBuild) download(ctx context.Context, dir string) (string, error) {
	system, file, sum := runtime.GOOS+"_"+runtime.GOARCH, filepath.Join(dir, "subrouter"), sha256.New()
	if b.sums[system] == "" {
		return "", fmt.Errorf("%s has no build for %s", b.name, system)
	}
	if err := triedAgain(ctx, func() error {
		build, err := get(ctx, http.MethodGet, b.at+b.files+system)
		if err != nil {
			return err
		}
		defer build.Body.Close()
		sum.Reset()
		return writeProgram(file, io.TeeReader(io.LimitReader(build.Body, 1<<30), sum))
	}); err != nil {
		return "", err
	}
	if hex.EncodeToString(sum.Sum(nil)) != b.sums[system] {
		return "", fmt.Errorf("%s is not the file that its SHA256SUMS names", b.files+system)
	}
	return file, nil
}

// systems is what uname -sm says, and what a build for that is called.
var systems = []struct{ said, name string }{{"Linux x86_64", "linux_amd64"}, {"Linux aarch64", "linux_arm64"}, {"Darwin arm64", "darwin_arm64"}, {"Darwin x86_64", "darwin_amd64"}}

// fetched is the part of a shell script that brings the build to another machine as $d/subrouter, without a byte through this one.
func (b *keptBuild) fetched() string {
	var known strings.Builder
	for _, system := range systems {
		if sum := b.sums[system.name]; sum != "" {
			fmt.Fprintf(&known, "'%s') s=%s h=%s;; ", system.said, system.name, sum)
		}
	}
	return fmt.Sprintf(`case "$(uname -s) $(uname -m)" in %s*) echo "%s has no build for $(uname -s) $(uname -m)" >&2; exit 1;; esac
n=0; until curl -fsSL --retry 5 --connect-timeout 20 --speed-limit 1000 --speed-time 60 -o "$d/subrouter" "%s$s"; do
  if [ $? = 22 ] || [ $n = 3 ]; then exit 1; fi; n=$((n+1)); sleep $n # 22 is an answer. curl itself asks again after some faults of the line and not after others
done
if command -v sha256sum >/dev/null; then sum=$(sha256sum "$d/subrouter"); else sum=$(shasum -a 256 "$d/subrouter"); fi
[ "${sum%%%% *}" = "$h" ] || { echo "what came is not the build of %[2]s" >&2; exit 1; }`, known.String(), b.name, b.at+b.files)
}

// read is a small page of GitHub's.
func read(ctx context.Context, url string) (page string, err error) {
	err = triedAgain(ctx, func() error {
		answer, err := get(ctx, http.MethodGet, url)
		if err != nil {
			return err
		}
		defer answer.Body.Close()
		text, err := io.ReadAll(io.LimitReader(answer.Body, 4<<20))
		page = string(text)
		return err
	})
	return page, err
}

// lineFault is that GitHub was not reached, was cut off or could not answer just then.
type lineFault struct{ error }

func (f lineFault) Unwrap() error { return f.error }

// triedAgainAfter is how long is waited before each further try. A variable for tests.
var triedAgainAfter = []time.Duration{time.Second, 3 * time.Second, 9 * time.Second}

// triedAgain asks GitHub, and again where the line was at fault. An answer that says no is one.
func triedAgain(ctx context.Context, ask func() error) (err error) {
	for _, pause := range triedAgainAfter {
		if err = ask(); !errors.As(err, new(lineFault)) || ctx.Err() != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "GitHub is asked again: %v\n", err)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pause):
		}
	}
	return ask()
}

func get(ctx context.Context, method, url string) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	quiet := time.AfterFunc(quietDownload, func() { cancel(fmt.Errorf("%s: no byte came for %s", url, quietDownload)) })
	request, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return nil, err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		quiet.Stop()
		return nil, lineFault{cmp.Or(context.Cause(ctx), err)}
	}
	response.Body = &timedBody{response.Body, ctx, quiet}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		if err = fmt.Errorf("%s: %s", url, response.Status); response.StatusCode >= 500 || response.StatusCode == http.StatusTooManyRequests {
			err = lineFault{err}
		}
		return nil, err
	}
	return response, nil
}

type timedBody struct {
	io.ReadCloser
	ctx   context.Context
	quiet *time.Timer
}

func (b *timedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.quiet.Reset(quietDownload)
	}
	if err != nil && err != io.EOF {
		err = lineFault{cmp.Or(context.Cause(b.ctx), err)}
	}
	return n, err
}

func (b *timedBody) Close() error {
	b.quiet.Stop()
	return b.ReadCloser.Close()
}

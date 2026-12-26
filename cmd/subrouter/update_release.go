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
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

// releases is where this repository's releases are, and never upstream's (PATCHES section 107). A variable for tests.
var releases = "https://github.com/discordwell/subrouter/releases/"

// quietDownload ends a download of which no byte came for that long. A variable for tests.
var quietDownload = time.Minute

var releaseName = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)$`)

func newestRelease(ctx context.Context) (string, error) {
	page, err := get(ctx, http.MethodHead, releases+"latest")
	if err != nil {
		return "", err
	}
	defer page.Body.Close()
	return path.Base(page.Request.URL.Path), nil // where GitHub sent this request on to
}

// newer is whether both are plain release numbers, and the first the higher one.
func newer(release, than string) bool {
	a, b := releaseName.FindStringSubmatch(release), releaseName.FindStringSubmatch(than)
	if a == nil || b == nil {
		return false
	}
	return slices.CompareFunc(a[1:], b[1:], func(x, y string) int { return cmp.Or(cmp.Compare(len(x), len(y)), cmp.Compare(x, y)) }) > 0
}

// download brings a release's file for this machine into dir, by the checksums that stand beside it.
func download(ctx context.Context, release, dir string) (string, error) {
	number := strings.TrimPrefix(release, "v")
	name := fmt.Sprintf("subrouter_%s_%s_%s", number, runtime.GOOS, runtime.GOARCH)
	sums, err := get(ctx, http.MethodGet, releases+"download/v"+number+"/SHA256SUMS")
	if err != nil {
		return "", err
	}
	defer sums.Body.Close()
	list, err := io.ReadAll(io.LimitReader(sums.Body, 1<<20))
	if err != nil {
		return "", err
	}
	build, err := get(ctx, http.MethodGet, releases+"download/v"+number+"/"+name)
	if err != nil {
		return "", err
	}
	defer build.Body.Close()
	file, sum := filepath.Join(dir, "subrouter"), sha256.New()
	if err := writeProgram(file, io.TeeReader(io.LimitReader(build.Body, 1<<30), sum)); err != nil {
		return "", err
	}
	if !strings.Contains("\n"+string(list), "\n"+hex.EncodeToString(sum.Sum(nil))+"  "+name+"\n") {
		return "", fmt.Errorf("%s is not the file that the release's SHA256SUMS names", name)
	}
	return file, nil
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
		return nil, errors.Join(context.Cause(ctx), err)
	}
	response.Body = &timedBody{response.Body, ctx, quiet}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		return nil, fmt.Errorf("%s: %s", url, response.Status)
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
	if cause := context.Cause(b.ctx); err != nil && cause != nil {
		err = cause
	}
	return n, err
}

func (b *timedBody) Close() error {
	b.quiet.Stop()
	return b.ReadCloser.Close()
}

package agentrun

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"
)

// Words are a command line on which a CLI answers one brief, keeps no conversation and prints its events. more goes before the brief.
func Words(cli CLI, brief string, more ...string) []string {
	if cli == Codex {
		return append(append([]string{"exec", "--ephemeral", "--skip-git-repo-check", "--json", "-s", "read-only"}, more...), brief)
	}
	return append(append([]string{"-p", "--output-format", "stream-json", "--verbose", "--no-session-persistence"}, more...), brief)
}

// Once runs a command of Words and returns what the CLI said. A CLI that is refused tries again by itself for minutes and says little of
// why, so from then on hopeless is asked every two seconds, and a reason that it gives twice in a row ends the CLI and is its error. The CLI has a session of
// its own, and all that it started ends with it: the Codex of npm starts the real one as a child, which would go on.
func Once(ctx context.Context, cli CLI, child *exec.Cmd, hopeless func() string) (r Result) {
	r.CLI = cli
	var stderr bytes.Buffer
	child.Stderr = &stderr
	events, err := child.StdoutPipe()
	inOwnSession(child)
	if err == nil {
		err = child.Start()
	}
	if err != nil {
		r.Status, r.Error = Failed, err.Error()
		return r
	}
	read, exited := make(chan struct{}), make(chan struct{})
	var refused atomic.Bool
	go func() {
		defer close(read)
		for lines := bufio.NewReaderSize(events, 64<<10); ; {
			line, err := lines.ReadBytes('\n')
			vendors[cli].read(line, &r)
			if refused.Store(r.Waiting != ""); err != nil {
				return
			}
		}
	}()
	go func() {
		<-read
		_ = child.Wait()
		close(exited)
	}()
	why, said := "", ""
	for look := time.NewTicker(2 * time.Second); why == ""; {
		select {
		case <-exited:
			look.Stop()
			if r.Status != Done {
				r.Status, r.Error = Failed, cmp.Or(r.Error, r.Waiting, lastLine(stderr.String()), "it ended without an answer")
			}
			return r
		case <-ctx.Done():
			why = cmp.Or(said, "it did not answer in time")
		case <-look.C:
			before := said
			if said = ""; refused.Load() {
				said = hopeless()
			}
			if said == before {
				why = said
			}
		}
	}
	killSession(child.Process, exited)
	<-exited
	r.Status, r.Error = Failed, why
	return r
}

func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

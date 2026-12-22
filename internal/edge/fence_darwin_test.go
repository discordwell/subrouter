//go:build !edge

package edge

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
)

// fence is sandbox-exec, where the kernel refuses the rest: the network but for the run's own ports, every file under
// the real home but for this folder and docs/design, every write outside the work folder, every other program (so no security, no
// launchctl), every system service but the list of users (so no Keychain), and a signal to any other process.
func fence(work, here string, first int, write bool, args []string) (*exec.Cmd, error) {
	var b strings.Builder
	say := func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }
	say("(version 1)(allow default)(deny network*)(deny file-write*)(deny process-exec*)(deny mach-lookup)(deny signal)(allow signal (target same-sandbox))")
	// The one service that is left says who the user is. The program will not start on a Mac that can't tell.
	say(`(allow mach-lookup (global-name "com.apple.system.opendirectoryd.libinfo"))`)
	for port := first; port < first+ports; port++ {
		say(`(allow network-bind network-inbound (local ip "localhost:%d"))(allow network-outbound (remote ip "localhost:%d"))`, port, port)
	}
	say("(allow network-bind network-inbound (local unix-socket (subpath %q)))(allow network-outbound (remote unix-socket (subpath %q)))", work, work)
	homes := []string{}
	if home, err := os.UserHomeDir(); err == nil {
		homes = append(homes, home)
	}
	if me, err := user.Current(); err == nil {
		homes = append(homes, me.HomeDir)
	}
	if len(homes) == 0 {
		return nil, fmt.Errorf("this machine does not say where its home is, so it cannot be fenced off")
	}
	for _, home := range homes {
		if real, err := filepath.EvalSymlinks(home); err == nil {
			say("(deny file-read* (subpath %q))", real)
		}
	}
	real, err := filepath.EvalSymlinks(here)
	if err != nil {
		return nil, err
	}
	say("(allow file-read* (subpath %q) (subpath %q) (subpath %q))", real, work, filepath.Join(real, "../../docs/design"))
	say(`(allow file-write* (subpath %q) (literal "/dev/null"))`, work)
	if write {
		say("(allow file-write* (subpath %q))", filepath.Join(real, "testdata"))
	}
	say("(allow process-exec (literal %q) (literal %q) (literal %q))", filepath.Join(work, "edge"), filepath.Join(work, "subrouter"), filepath.Join(work, "security"))
	return exec.Command("/usr/bin/sandbox-exec", append([]string{"-p", b.String(), filepath.Join(work, "edge")}, args...)...), nil
}

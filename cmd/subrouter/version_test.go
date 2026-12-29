package main

import (
	"bytes"
	"testing"

	"github.com/discordwell/subrouter/internal/buildversion"
)

// `sr update` asks another build for its version and reads this line of it, of an older one too.
func TestVersionCommandPrintsBuildIdentity(t *testing.T) {
	was := versionOut
	t.Cleanup(func() { versionOut = was })
	for _, args := range [][]string{{"subrouter", "version"}, {"sr", "version"}, {"sr", "--version"}} {
		var out bytes.Buffer
		versionOut = &out
		err := runForProgram(args[0], args[1:])
		if read := versionLine.FindStringSubmatch(out.String()); err != nil || read == nil || read[1] != buildversion.Get().Version {
			t.Errorf("%v: %v, and an update reads %q in %q", args, err, read, out.String())
		}
	}
}

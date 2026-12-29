package buildversion

import (
	"runtime/debug"
	"strings"
	"testing"
)

// A build is named in two places that a person and `sr update` compare: a daemon's page says Version, and the
// update reads the same out of the line that `version` prints (versionLine in cmd/subrouter/update.go).
func TestABuildHasOneNameOnThePageAndInItsLine(t *testing.T) {
	defer func(v, c string, read func() (*debug.BuildInfo, bool)) { version, commit, readBuildInfo = v, c, read }(version, commit, readBuildInfo)
	for _, c := range []struct{ version, commit, module, name, line string }{
		{"v1.2.3", "0123456789abcdef", "v0.0.1", "v1.2.3", "v1.2.3 (commit 0123456789ab, built "},
		{"", "", "v0.9.0", "v0.9.0", "v0.9.0 (commit abcdef012345-dirty, built "},
		{"", "", "(devel)", "devel+abcdef012345-dirty", "devel (commit abcdef012345-dirty, built "},
	} {
		version, commit = c.version, c.commit
		readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{Main: debug.Module{Version: c.module},
				Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "abcdef0123456789"}, {Key: "vcs.modified", Value: "true"}}}, true
		}
		if name, line := Version(), Get().String(); name != c.name || !strings.HasPrefix(line, c.line) {
			t.Errorf("a build stamped %q from module %s is %q, and its line says %q", c.version, c.module, name, line)
		}
	}
}

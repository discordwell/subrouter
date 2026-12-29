// Package publiccheck keeps two things out of this public repository, whoever writes them and wherever: the addresses of people's
// machines, and whatever fetches upstream's releases. Names, emails and hosts it can't know: the hooks in ops/hooks look for those on
// the machine of whoever commits.
package publiccheck

import (
	"bytes"
	"net/netip"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// An address of 100.64.0.0/10 or fd7a:115c:a1e0::/48 is one that Tailscale gave to somebody's machine, unless it is one of these:
// two blocks of placeholders, Tailscale's own 100.100.100.100, and made-up ones in the tests of upstream and of ops/hooks. Don't add
// one of a real machine. New examples go into 100.64.0.0/16.
var (
	tailnet      = []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("fd7a:115c:a1e0::/48")}
	placeholders = []netip.Prefix{netip.MustParsePrefix("100.64.0.0/16"), netip.MustParsePrefix("100.88.0.0/16")}
	madeUp       = strings.Fields(`100.100.100.100 100.100.1.2 100.99.8.37 100.99.8.38 100.99.99.99 100.80.0.5 100.82.214.112 100.94.126.75
		fd7a:115c:a1e0:: fd7a:115c:a1e0::1 fd7a:115c:a1e0::9 fd7a:115c:a1e0::10:1 fd7a:115c:a1e0::10:3 fd7a:115c:a1e0::10:7`)
	addressRE = regexp.MustCompile(`[0-9][0-9.]*\.[0-9.]*[0-9]|(?i:fd7a:[0-9a-f:]*)`)
)

func addresses(line string) (found []string) {
	for _, text := range addressRE.FindAllString(line, -1) {
		at, err := netip.ParseAddr(text)
		if err != nil { // the end of a sentence, or of a port that is not there
			at, _ = netip.ParseAddr(strings.TrimRight(text, ":"))
		}
		in := func(p netip.Prefix) bool { return p.Contains(at) }
		if slices.ContainsFunc(tailnet, in) && !slices.ContainsFunc(placeholders, in) && !slices.Contains(madeUp, at.String()) {
			found = append(found, text)
		}
	}
	return found
}

// This fork publishes its own releases (ops/PATCHES.md §107), so nothing fetches, installs or verifies those of manaflow-ai/subrouter:
// by no address of a release, of the API or of a raw file, by no gh --repo or -R and by no go install, comments and pages included. In
// code the bare name is one too, the way a script names its default repository. A comment may credit a port, and Go may quote the old
// import path, by which install-daemon knows a binary from before the module was renamed (§106).
var (
	upstreamRE = regexp.MustCompile(`(?i)(?:github\.com/manaflow-ai/subrouter/releases|\brepos/manaflow-ai/subrouter|raw\.githubusercontent\.com/manaflow-ai/subrouter|(?:--repo[= ]|-R\s*)manaflow-ai/subrouter|github\.com/manaflow-ai/subrouter/[^\s"'\x60]*@)`)
	nameRE     = regexp.MustCompile(`(?i)manaflow-ai/subrouter`)
	oldPathRE  = regexp.MustCompile(`(?i)"github\.com/manaflow-ai/subrouter/`)
	codeRE     = regexp.MustCompile(`\.(?:go|sh|bash|py|js|mjs|cjs|ts|json|toml|ya?ml|service)$|(?:^|/)(?:Makefile|Dockerfile)$`)
	commentRE  = regexp.MustCompile(`^\s*(?://|#|/\*|<!--)`)
	starRE     = regexp.MustCompile(`^\s*\*`) // goes on with a comment in Go and JavaScript, and is an arm of a case in a shell
)

func upstreams(rel, line string, code bool) []string {
	slashes := slices.Contains([]string{".go", ".js", ".mjs", ".cjs", ".ts"}, path.Ext(rel))
	if urls := upstreamRE.FindAllString(line, -1); urls != nil || !code || commentRE.MatchString(line) || slashes && starRE.MatchString(line) {
		return urls
	}
	if path.Ext(rel) == ".go" {
		line = oldPathRE.ReplaceAllString(line, "")
	}
	return nameRE.FindAllString(line, -1)
}

func TestNothingPrivateAndNothingOfUpstreams(t *testing.T) {
	// What it looks for, and what it lets by.
	for _, c := range []struct {
		rel, line string
		addresses int
		upstreams int
	}{
		{"a.md", "peer at 100.113.9.9:31416, and 100.64.10.3,100.113.9.10.", 2, 0},
		{"a.md", "peer [FD7A:115C:A1E0::dead:beef]:443, or fd7a:115c:a1e0::dead:beee:", 2, 0},
		{"a.md", "100.64.10.3 100.88.0.9 100.100.100.100 100.63.1.1 100.128.0.1 10.100.113.9 1100.113.9.9 100.113.9.9.1 fd7a:115c:a1e0::/48", 0, 0},
		{"a.md", "a fork of manaflow-ai/subrouter; gh release download --repo manaflow-ai/subrouter; gh release view -R manaflow-ai/subrouter", 0, 2},
		{"a.md", "curl https://github.com/Manaflow-AI/subrouter/releases/latest/x, go install github.com/manaflow-ai/subrouter/cmd/subrouter@v0.1.1", 0, 2},
		{"a.sh", `  *) repo="manaflow-ai/subrouter" ;;`, 0, 1},
		{"a.sh", "# from manaflow-ai/subrouter, by https://raw.githubusercontent.com/manaflow-ai/subrouter/main/x.sh", 0, 1},
		{"a.go", `u, old := "https://api.github.com/repos/manaflow-ai/subrouter", "github.com/manaflow-ai/subrouter/cmd/subrouter"`, 0, 1},
		{"a.go", "// Ported from upstream manaflow-ai/subrouter #370.", 0, 0},
	} {
		if a, u := addresses(c.line), upstreams(c.rel, c.line, codeRE.MatchString(c.rel)); len(a) != c.addresses || len(u) != c.upstreams {
			t.Errorf("%s: %s\nhas %q and %q, want %d and %d", c.rel, c.line, a, u, c.addresses, c.upstreams)
		}
	}

	root := filepath.Join("..", "..")
	list, err := exec.Command("git", "-C", root, "ls-files", "-z").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range strings.Split(strings.TrimRight(string(list), "\x00"), "\x00") {
		if strings.HasPrefix(rel, "ops/publiccheck/") {
			continue
		}
		text, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil || bytes.IndexByte(text[:min(len(text), 8192)], 0) >= 0 {
			text = nil // it is gone, or no text; its name counts
		}
		code := codeRE.MatchString(rel) || bytes.HasPrefix(text, []byte("#!"))
		for n, line := range strings.Split(rel+"\n"+string(text), "\n") {
			for _, address := range addresses(line) {
				t.Errorf("%s:%d: %s is the address of somebody's machine in Tailscale, and this repository is public; write one of 100.64.0.0/16, as in 100.64.0.10", rel, n, address)
			}
			if rel != "ops/PATCHES.md" { // which tells what was
				for _, found := range upstreams(rel, line, code) {
					t.Errorf("%s:%d: %s; fetch discordwell/subrouter's releases instead (ops/PATCHES.md §107)", rel, n, found)
				}
			}
		}
	}
}

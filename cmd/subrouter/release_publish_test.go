package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The publisher makes a missing release, replaces a draft, waits for a late
// attestation, and changes nothing in a release that is out. A published release
// that can still change, or a tag that it cannot look up, stops it.
func TestGitHubReleasePublisher(t *testing.T) {
	requireDeployScriptTools(t, "bash", "jq", "sha256sum")
	assetDir, fakeBin := t.TempDir(), t.TempDir()
	assetBody := []byte("release bytes\n")
	digest := sha256.Sum256(assetBody)
	writeTestFile(t, filepath.Join(assetDir, "asset.bin"), string(assetBody))
	writeTestFile(t, filepath.Join(assetDir, "SHA256SUMS"), fmt.Sprintf("%x  asset.bin\n", digest))
	writeExecutableTestFile(t, filepath.Join(fakeBin, "sleep"), "#!/bin/sh\nexit 0\n")
	writeExecutableTestFile(t, filepath.Join(fakeBin, "gh"), `#!/bin/sh
set -eu
printf '%s\n' "$*" >>"$FAKE_DIR/calls"
operation="$1 $2"
shift 2
state="$(cat "$FAKE_DIR/state")"
case "$operation" in
  "release view")
    case "$*" in
      *"isDraft,isImmutable,assets"*)
        [ "$state" != missing ] || exit 1
        find "$FAKE_ASSET_DIR" -maxdepth 1 -type f -print0 \
          | sort -z \
          | xargs -0 sha256sum \
          | awk '{name=$2; sub(/^.*\//,"",name); printf "%s\tsha256:%s\n", name, $1}' \
          | LC_ALL=C sort
        ;;
      *"--jq"*)
        [ "$state" = immutable ] || exit 1
        printf 'true\n'
        ;;
      *)
        case "$state" in
          missing) printf 'release not found\n' >&2; exit 1 ;;
          "no access") printf 'HTTP 404: Not Found (https://api.github.com/repos/no-access/private-repo/releases/tags/v0.1.52)\n' >&2; exit 1 ;;
          draft) printf '{"isDraft":true,"isImmutable":false}\n' ;;
          immutable) printf '{"isDraft":false,"isImmutable":true}\n' ;;
          mutable) printf '{"isDraft":false,"isImmutable":false}\n' ;;
        esac
        ;;
    esac
    ;;
  "release delete") [ "$state" = draft ] && echo missing >"$FAKE_DIR/state" ;;
  "release create")
    while [ "$1" != --notes-file ]; do shift; done
    cp "$2" "$FAKE_DIR/notes"
    [ "$state" = missing ] && echo draft >"$FAKE_DIR/state"
    ;;
  "release upload") [ "$state" = draft ] ;;
  "release edit") [ "$state" = draft ] && echo immutable >"$FAKE_DIR/state" ;;
  "release verify-asset")
    [ "$state" = immutable ] || exit 1
    if [ -e "$FAKE_DIR/late" ]; then
      rm "$FAKE_DIR/late"
      printf 'attestation index has not propagated\n' >&2
      exit 1
    fi
    printf '{}\n'
    ;;
  "attestation verify")
    printf '[{"verificationResult":{"statement":{"subject":[{"name":"asset","digest":{"sha256":"%s"}}]}}}]\n' "$FAKE_DIGEST"
    ;;
  *) exit 2 ;;
esac
`)
	// The scripts beside a changelog and texts of their own.
	const says = "What 0.3.0 brings.\n\n**Updating**\n\nHow.\n"
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "docs", "releases"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"CHANGELOG.md":           "# Changelog\n\n## 0.7.0\n\nNot released yet.\n\n## 0.6.0\n\nAll of it.\n\n## 0.4.0\n\nAll of it.\n\n## 0.3.0, 29 December 2026\n\nAll of it.\n\n## 0.2.0\n\nOld.\n",
		"docs/releases/0.3.0.md": says,
		"docs/releases/0.4.0.md": "What 0.4.0 brings. Not released yet.\n",
		"docs/releases/0.5.0.md": "What 0.5.0 brings.\n",
		"docs/releases/0.7.0.md": "What 0.7.0 brings.\n",
	} {
		writeTestFile(t, filepath.Join(repo, name), text)
	}
	for _, name := range []string{"publish-github-release.sh", "release-notes.sh"} {
		script, err := os.ReadFile(filepath.Join("..", "..", "scripts", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(repo, "scripts"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeExecutableTestFile(t, filepath.Join(repo, "scripts", name), string(script))
	}
	for _, test := range []struct {
		tag, state string
		changes    string // what is done to the release
		ends       string // the state it is left in
		says       string // the end of its text
	}{
		{"v0.3.0", "missing", "create upload edit", "immutable", says},
		{"v0.3.0", "draft", "delete create upload edit", "immutable", says},
		{"v0.3.0", "immutable", "", "immutable", ""},
		{"v0.3.0", "mutable", "", "mutable", ""},
		{"v0.3.0", "no access", "", "no access", ""},
		{"v0.3.0-rc.1", "missing", "create upload edit", "immutable", "`SUBROUTER_VERSION=0.3.0-rc.1` before install.sh does.\n\n" + says},
		{"v0.6.0-rc.1", "missing", "create upload edit", "immutable", "`SUBROUTER_VERSION=0.6.0-rc.1` before install.sh does.\n"},
		{"v0.4.0", "missing", "", "missing", ""}, // its text says that it is not out
		{"v0.5.0", "missing", "", "missing", ""}, // the list of changes does not have it
		{"v0.6.0", "missing", "", "missing", ""}, // it has no text
		{"v0.7.0", "missing", "", "missing", ""}, // its section says that it is not out
	} {
		t.Run(test.tag+" "+test.state, func(t *testing.T) {
			dir := t.TempDir()
			writeTestFile(t, filepath.Join(dir, "state"), test.state+"\n")
			writeTestFile(t, filepath.Join(dir, "late"), "")
			command := exec.Command(mustLookPath(t, "bash"), filepath.Join(repo, "scripts", "publish-github-release.sh"), assetDir)
			command.Env = append(os.Environ(),
				"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"GH_REPO=discordwell/subrouter", "TAG_NAME="+test.tag, "SOURCE_COMMIT="+strings.Repeat("b", 40),
				"FAKE_DIR="+dir, "FAKE_ASSET_DIR="+assetDir, fmt.Sprintf("FAKE_DIGEST=%x", digest))
			output, err := command.CombinedOutput()
			calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
			var changes []string
			for _, change := range []string{"delete", "create", "upload", "edit"} {
				if strings.Contains(string(calls), "release "+change) {
					changes = append(changes, change)
				}
			}
			state, _ := os.ReadFile(filepath.Join(dir, "state"))
			if (err == nil) != (test.ends == "immutable") || strings.Join(changes, " ") != test.changes || strings.TrimSpace(string(state)) != test.ends ||
				strings.Contains(string(calls), "--clobber") || strings.Count(string(calls), "--prerelease --latest=false") != map[bool]int{true: 2}[strings.Contains(test.tag, "-")] || err == nil && !strings.Contains(string(calls), "release verify-asset") {
				t.Fatalf("ended with %v, after %q the release is %s\n%s\ncalls:\n%s", err, changes, state, output, calls)
			}
			if notes, _ := os.ReadFile(filepath.Join(dir, "notes")); !strings.HasSuffix(string(notes), test.says) || test.tag == "v0.3.0" && string(notes) != test.says {
				t.Errorf("the release says %q, want %q", notes, test.says)
			}
		})
	}
}

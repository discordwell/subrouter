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
  "release create") [ "$state" = missing ] && echo draft >"$FAKE_DIR/state" ;;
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
	for _, test := range []struct {
		state   string
		changes string // what is done to the release
		ends    string // the state it is left in
	}{
		{"missing", "create upload edit", "immutable"},
		{"draft", "delete create upload edit", "immutable"},
		{"immutable", "", "immutable"},
		{"mutable", "", "mutable"},
		{"no access", "", "no access"},
	} {
		t.Run(test.state, func(t *testing.T) {
			dir := t.TempDir()
			writeTestFile(t, filepath.Join(dir, "state"), test.state+"\n")
			writeTestFile(t, filepath.Join(dir, "late"), "")
			command := exec.Command(mustLookPath(t, "bash"), filepath.Join("..", "..", "scripts", "publish-github-release.sh"), assetDir)
			command.Env = append(os.Environ(),
				"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"GH_REPO=discordwell/subrouter", "TAG_NAME=v0.1.52", "SOURCE_COMMIT="+strings.Repeat("b", 40),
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
				strings.Contains(string(calls), "--clobber") || err == nil && !strings.Contains(string(calls), "release verify-asset") {
				t.Fatalf("ended with %v, after %q the release is %s\n%s\ncalls:\n%s", err, changes, state, output, calls)
			}
		})
	}
}

#!/bin/bash
# build.sh <checkout with its history> <out>: the programs of old.py. mac and box are the supervisors that run on the three machines.
set -e; cd "$1"; out=$2; here=$(cd "$(dirname "$0")" && pwd); mkdir -p "$out"; export CGO_ENABLED=0
pkg=github.com/discordwell/subrouter; head=$(git rev-parse HEAD)
for one in mac:24c12612 box:165a4f7a; do
  git worktree add -q --detach "$out/tree" "${one#*:}"; (cd "$out/tree" && go build -trimpath -o "$out/${one%%:*}" ./cmd/subrouter); git worktree remove --force "$out/tree"
done
git worktree add -q --detach "$out/tree" "$head"; cp "$here/riglogins_test.go.txt" "$out/tree/cmd/subrouter/riglogins_test.go"; python3 "$here/faults.py" "$out/tree"
cd "$out/tree"; n=0
for kind in good good2 dead fewer noflag hangs slow; do n=$((n+1)); fault=$kind; case $kind in good*) fault= ;; esac
  go build -trimpath -ldflags "-X $pkg/internal/buildversion.version=v9.9.$n -X main.rigFault=$fault" -o "$out/$kind" ./cmd/subrouter; done
sed -i.x '/^func TestMain(/,/^}/d' cmd/subrouter/supervisor_test.go 2>/dev/null; rm -f cmd/subrouter/*.x
mkdir -p rigl && cp "$here/riglogins_test.go.txt" rigl/logins_test.go && go test -c -o "$out/logins" ./rigl
cd "$1" 2>/dev/null || cd /; git -C "$1" worktree remove --force "$out/tree" 2>/dev/null || true; ls -la "$out"

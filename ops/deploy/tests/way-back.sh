#!/usr/bin/env bash
# way-back.sh COMMIT...   The way back with real programs: three machines go from each of these builds, oldest first, to that of this
# folder, back by one with `sr update --everywhere previous`, and forward again (cmd/subrouter/way_back_test.go). A build is the one that
# GitHub keeps, whose bytes the machines run, and else one of its source. SUPERVISOR=COMMIT is the build that holds the third machine's
# sockets, as on a Mac that nobody has signed in to anew.
set -euo pipefail
cd "$(dirname "$0")/../../.."
dir=$(mktemp -d); trap 'rm -rf "$dir"' EXIT; chmod 755 "$dir"
system=$(go env GOOS)_$(go env GOARCH)

# program COMMIT FILE
program() {
  local at="https://github.com/discordwell/subrouter/releases/download/build-${1:0:12}" sum
  if curl -fsSL --retry 3 -o "$2" "$at/subrouter_devel_$system" && sum=$(curl -fsSL --retry 3 "$at/SHA256SUMS" | awk -v file="subrouter_devel_$system" '$2 == file { print $1 }') &&
    [ -n "$sum" ] && echo "$sum  $2" | sha256sum --check --quiet; then
    echo "$1: the build that GitHub keeps"
  else
    git cat-file -e "$1^{commit}" 2>/dev/null || git fetch --quiet --depth=1 origin "$1"
    mkdir "$2.source" && git archive "$1" | tar -x -C "$2.source"
    (cd "$2.source" && CGO_ENABLED=0 go build -ldflags "-X github.com/discordwell/subrouter/internal/buildversion.commit=${1:0:12}" -o "$2" ./cmd/subrouter)
    echo "$1: built from its source"
  fi
  chmod 755 "$2"
}

builds=()
for commit in "$@"; do program "$commit" "$dir/$commit"; builds+=("$dir/$commit"); done
CGO_ENABLED=0 go build -o "$dir/this" ./cmd/subrouter
[ -z "${SUPERVISOR:-}" ] || { program "$SUPERVISOR" "$dir/supervisor"; export WAY_BACK_SUPERVISOR="$dir/supervisor"; }
WAY_BACK="${builds[*]} $dir/this" go test -count=1 -v -timeout 30m -run '^TestTheWayBackThroughRealBuilds$' ./cmd/subrouter

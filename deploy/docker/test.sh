#!/usr/bin/env sh
# Runs the tests in Docker, where nothing that a test does can reach this machine's logins, settings or daemon: the repository is
# the only folder of yours in there, read-only, and there is no network but the container's own.
#
#   ./deploy/docker/test.sh                                 the whole Go suite
#   ./deploy/docker/test.sh ./cmd/subrouter -run TestFoo    as `go test` takes it
#   ./deploy/docker/test.sh ops ./deploy/tests              the tools in ops/, which is a module of its own; alone it is all of them
#
# SUBROUTER_TEST_NETWORK=1 opts out of --network none for a future test that
# genuinely needs DNS; the default network namespace has loopback only, which
# is all httptest needs.
set -eu

script_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
repo_root=$(CDPATH='' cd -- "${script_dir}/../.." && pwd)

die() {
  echo "test: $*" >&2
  exit 1
}
command -v docker >/dev/null 2>&1 || die "docker is required"

network_args="--network none"
if [ "${SUBROUTER_TEST_NETWORK:-0}" = "1" ]; then
  network_args=""
fi

# The scripts' tests make folders that nobody may write, so they run as you and not as root. They need no module.
if [ "${1:-}" = ops ]; then
  shift
  [ "$#" -gt 0 ] || set -- ./...
  # shellcheck disable=SC2086
  exec docker run --rm --init ${network_args} --user "$(id -u):$(id -g)" \
    -e HOME=/tmp -e GOCACHE=/tmp/go-cache -e GOPATH=/tmp/go \
    -v "${repo_root}:/src:ro" \
    -w /src/ops golang:1.26-bookworm go test -count=1 "$@"
fi
[ "$#" -gt 0 ] || set -- ./...

image=subrouter-test
# The module volume is seeded from the image layer only while EMPTY. After
# go.mod gains a dependency, the stale volume masks the rebuilt layer and
# `go test` fails under --network none with a confusing dial error; the fix is
# `docker volume rm subrouter-test-gomod` (or SUBROUTER_TEST_NETWORK=1 once).
gomod_volume=subrouter-test-gomod
gobuild_volume=subrouter-test-gobuild

docker build --target test -t "${image}" "${repo_root}" || die "docker build --target test failed"

# Go itself deletes only what no build used for five days, and this volume once had 17 GB after three. Over 6 GB it starts anew,
# which costs one full compile. Docker keeps it while another run uses it.
held_kib=$(docker run --rm --network none -v "${gobuild_volume}:/root/.cache/go-build" "${image}" du -sk /root/.cache/go-build | cut -f1)
if [ "${held_kib:-0}" -gt 6291456 ]; then
  docker volume rm "${gobuild_volume}" || echo "test: the build cache has over 6 GB and is in use, so it stays for now" >&2
fi

# The three cleared vars are HOME-derived fallbacks (see storepath.StateDir
# and broker.DefaultConfigPath), so with HOME pinned to /home/agent they
# resolve to the very same container paths either way -- the canary test
# asserts exactly that. They are cleared for the go test invocation because
# many existing tests isolate themselves with t.Setenv("HOME", ...) alone and
# an explicit override would defeat that isolation (it turns ~25
# cmd/subrouter tests red). Nothing host-side can leak through here: docker
# run passes no host environment, and no host path is mounted.
# --init matters for correctness: without a PID 1 reaper the process-group
# lifecycle tests see their killed descendants as zombies that still answer
# signal probes, and fail.
# shellcheck disable=SC2086
exec docker run --rm --init ${network_args} \
  -v "${repo_root}:/src:ro" \
  -v "${gomod_volume}:/go/pkg/mod" \
  -v "${gobuild_volume}:/root/.cache/go-build" \
  "${image}" \
  env -u SUBROUTER_STATE_DIR -u SUBROUTER_CLOUD_CONFIG -u CODEX_HOME go test "$@"

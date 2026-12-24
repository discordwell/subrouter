#!/usr/bin/env sh
# The folders that compose.sh mounts: one for each profile's state, begun with a config.json, and one for team-cloud.json.
set -eu

script_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
secret_dir="${SUBROUTER_DOCKER_SECRET_DIR:-${script_dir}/secrets}"
state_dir="${SUBROUTER_DOCKER_STATE_DIR:-$(dirname -- "${secret_dir}")/state}"
umask 077

die() {
  echo "init-state: $*" >&2
  exit 1
}

for directory in "${secret_dir}" "${state_dir}" "${state_dir}/local" "${state_dir}/team"; do
  [ ! -L "${directory}" ] || die "a directory must not be a symlink: ${directory}"
  if [ -e "${directory}" ] && [ ! -d "${directory}" ]; then
    die "not a directory: ${directory}"
  fi
  mkdir -p "${directory}"
  chmod 0700 "${directory}"
done
for profile in local team; do
  # Every address of the container, which compose publishes on loopback alone, and a heap below its 256 MiB.
  [ -e "${state_dir}/${profile}/config.json" ] ||
    printf '{\n  "listen": "0.0.0.0:31415",\n  "memory": "192MiB"\n}\n' >"${state_dir}/${profile}/config.json"
done

echo "Docker state directories are ready in ${state_dir}."
echo "The daemon starts once a token is good on it:"
echo "  ${script_dir}/compose.sh local run --rm subrouter-local token mint <name> --role admin"
echo "For team mode, copy an authenticated cloud.json to ${secret_dir}/team-cloud.json with mode 0600."

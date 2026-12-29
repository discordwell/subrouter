#!/usr/bin/env bash
# build-release.sh VERSION [OS/ARCH...]: the programs of a release, or those of these systems alone, with their checksums.
# The same commit of main gives the same bytes in each clone that knows origin/main, so anybody can check what GitHub keeps.
set -euo pipefail

version="${1:-0.1.0}"
shift || true
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
out_dir="${root}/dist/release"
commit="$(git -C "${root}" rev-parse --short=12 HEAD 2>/dev/null || echo unknown)"
build_date="$(TZ=UTC git -C "${root}" show -s --date=format-local:%Y-%m-%dT%H:%M:%SZ --format=%cd HEAD 2>/dev/null || date -u +%Y-%m-%dT%H:%M:%SZ)"
mainline="local-build"
if git -C "${root}" show-ref --verify --quiet refs/remotes/origin/main && git -C "${root}" merge-base --is-ancestor "${commit}" origin/main 2>/dev/null; then mainline="origin/main"; fi
version_pkg="github.com/discordwell/subrouter/internal/buildversion"
ldflags="-s -w -X ${version_pkg}.version=${version} -X ${version_pkg}.commit=${commit} -X ${version_pkg}.buildDate=${build_date} -X ${version_pkg}.mainline=${mainline}"

# By itself Go writes into a program what git's tags say, which GitHub's own checkout lacks, and builds with whichever Go is newer.
export GOTOOLCHAIN="go$(awk '$1 == "go" { print $2 }' "${root}/go.mod")"

rm -rf "${out_dir}"
mkdir -p "${out_dir}"

build() {
  local goos="$1"
  local goarch="$2"
  local goarm="${3:-}"
  local suffix=""
  local arch_name="${goarch}"
  if [[ -n "${goarm}" ]]; then
    arch_name="armv${goarm}"
  fi
  if [[ "${goos}" == "windows" ]]; then
    suffix=".exe"
  fi
  local output="${out_dir}/subrouter_${version}_${goos}_${arch_name}${suffix}"
  echo "building ${output}"
  if [[ -n "${goarm}" ]]; then
    GOOS="${goos}" GOARCH="${goarch}" GOARM="${goarm}" CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="${ldflags}" -o "${output}" ./cmd/subrouter
  else
    GOOS="${goos}" GOARCH="${goarch}" CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="${ldflags}" -o "${output}" ./cmd/subrouter
  fi
}

[[ $# -gt 0 ]] || set -- darwin/{amd64,arm64} linux/{amd64,arm64,386,arm/6,arm/7} windows/{amd64,arm64,386} freebsd/{amd64,arm64,386} openbsd/{amd64,arm64} netbsd/{amd64,arm64}
for target in "$@"; do
  IFS=/ read -r goos goarch goarm <<<"${target}"
  build "${goos}" "${goarch}" "${goarm}"
done

(cd "${out_dir}" && shasum -a 256 subrouter_* > SHA256SUMS)

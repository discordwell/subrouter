#!/usr/bin/env bash
# release-notes.sh VERSION: the text of a release, which is its section of CHANGELOG.md. A release without one is not made. A version
# with a suffix, such as 0.3.0-rc.1, is a trial of the way there, and says so.
set -euo pipefail

version="${1:?usage: release-notes.sh VERSION}"
plain="${version%%-*}"
changelog="$(dirname "${BASH_SOURCE[0]}")/../CHANGELOG.md"
section=""
if [[ -f "${changelog}" ]]; then
  section="$(awk -v head="## ${plain}" '/^## / { on = $0 == head || index($0, head " ") == 1; next } on' "${changelog}" | sed -e '/./,$!d')"
fi

if [[ "${version}" != "${plain}" ]]; then
  echo "This is a trial of release ${plain} and no release: it is there to see that building, publishing and installing work. Nothing installs it by itself. \`SUBROUTER_VERSION=${version}\` before install.sh does."
  [[ -z "${section}" ]] || printf '\n%s\n' "${section}"
  exit 0
fi
if [[ -z "${section}" ]]; then
  echo "CHANGELOG.md has no section \"## ${version}\", and it is the text of the release" >&2
  exit 1
fi
if grep -qi '^not released yet' <<<"${section}"; then
  echo "CHANGELOG.md says of ${version} that it is not released yet" >&2
  exit 1
fi
printf '%s\n' "${section}"

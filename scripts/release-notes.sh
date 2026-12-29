#!/usr/bin/env bash
# release-notes.sh VERSION: the text of a release, which is docs/releases/VERSION.md. It is short and links to the section of
# CHANGELOG.md, so a release without either is not made, nor one of which either says that it is not released yet. A version with a
# suffix, such as 0.3.0-rc.1, is a trial of the way there, and says so.
set -euo pipefail

version="${1:?usage: release-notes.sh VERSION}"
plain="${version%%-*}"
root="$(dirname "${BASH_SOURCE[0]}")/.."
page="docs/releases/${plain}.md"
text=""
[[ ! -f "${root}/${page}" ]] || text="$(sed -e '/./,$!d' "${root}/${page}")"

if [[ "${version}" != "${plain}" ]]; then
  echo "This is a trial of release ${plain} and no release: it is there to see that building, publishing and installing work. Nothing installs it by itself. \`SUBROUTER_VERSION=${version}\` before install.sh does."
  [[ -z "${text}" ]] || printf '\n%s\n' "${text}"
  exit 0
fi
section="$(awk -v head="## ${plain}" '/^## / { on = $0 == head || index($0, head " ") == 1 || index($0, head ",") == 1; next } on' "${root}/CHANGELOG.md" 2>/dev/null || true)"
if [[ -z "${text}" ]]; then
  echo "there is no ${page}, and it is the text of the release" >&2
  exit 1
fi
if [[ -z "${section//[[:space:]]/}" ]]; then
  echo "CHANGELOG.md has no section \"## ${plain}\", to which the text of the release links" >&2
  exit 1
fi
for said in "${text}" "${section}"; do
  if grep -qi 'not released yet' <<<"${said}"; then
    echo "${page} or CHANGELOG.md says of ${plain} that it is not released yet" >&2
    exit 1
  fi
done
printf '%s\n' "${text}"

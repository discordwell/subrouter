#!/bin/sh
set -eu

repo="discordwell/subrouter"
version="${SUBROUTER_VERSION:-latest}"
install_dir="${SUBROUTER_INSTALL_DIR:-}"
install_aliases="${SUBROUTER_INSTALL_ALIASES:-1}"
# A file that gets the installed version, for whoever compares many machines. Without it none is written.
version_file="${SUBROUTER_VERSION_FILE:-}"

need() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "$1 is required" >&2
    exit 1
  fi
}

need curl
need uname

os="$(uname -s | tr '[:upper:]' '[:lower:]')"
arch="$(uname -m)"
case "$os" in
  darwin) goos="darwin" ;;
  linux) goos="linux" ;;
  freebsd) goos="freebsd" ;;
  netbsd) goos="netbsd" ;;
  openbsd) goos="openbsd" ;;
  *)
    echo "unsupported OS: $os" >&2
    exit 1
    ;;
esac

case "$arch" in
  x86_64|amd64) goarch="amd64" ;;
  arm64|aarch64) goarch="arm64" ;;
  i386|i686) goarch="386" ;;
  armv6l) goarch="armv6" ;;
  armv7l|armv7) goarch="armv7" ;;
  *)
    echo "unsupported architecture: $arch" >&2
    exit 1
    ;;
esac

if [ "$version" = "latest" ]; then
  version="$(
    curl -fsSIL -o /dev/null -w '%{url_effective}' "https://github.com/$repo/releases/latest" |
      sed -n 's#.*/tag/v\{0,1\}\([^/?#]*\).*#\1#p' |
      head -n 1
  )"
  if [ -z "$version" ]; then
    version="$(
      curl -fsSL "https://api.github.com/repos/$repo/releases/latest" |
        sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"v\{0,1\}\([^"]*\)".*/\1/p' |
        head -n 1
    )"
  fi
fi

if [ -z "$version" ]; then
  echo "could not resolve Subrouter version" >&2
  exit 1
fi
version="${version#v}"
case "$version" in
  ""|-*|*[!0-9A-Za-z.-]*)
    echo "invalid Subrouter version: $version" >&2
    exit 1
    ;;
esac
case "$install_aliases" in
  0|1) ;;
  *)
    echo "SUBROUTER_INSTALL_ALIASES must be 0 or 1" >&2
    exit 1
    ;;
esac

asset="subrouter_${version}_${goos}_${goarch}"
base_url="${SUBROUTER_DOWNLOAD_BASE:-https://github.com/$repo/releases/download/v$version}"

if [ -z "$install_dir" ]; then
  # Where the daemon of this system has its program, so that there is one and not two.
  if [ "$(id -u)" = "0" ]; then
    install_dir="/usr/local/bin"
  elif [ "$goos" = "darwin" ]; then
    install_dir="$HOME/bin"
  else
    install_dir="$HOME/.local/bin"
  fi
fi

tmp_dir="$(mktemp -d)"
staged_binary=""
staged_version=""
cleanup() {
  [ -z "$staged_binary" ] || rm -f -- "$staged_binary"
  [ -z "$staged_version" ] || rm -f -- "$staged_version"
  rm -rf "$tmp_dir"
}
trap cleanup EXIT INT TERM

curl -fsSL "$base_url/$asset" -o "$tmp_dir/subrouter"
curl -fsSL "$base_url/SHA256SUMS" -o "$tmp_dir/SHA256SUMS"

if command -v sha256sum >/dev/null 2>&1; then
  expected="$(awk -v asset="$asset" '$2 == asset || $2 == "*" asset {print $1}' "$tmp_dir/SHA256SUMS")"
  actual="$(sha256sum "$tmp_dir/subrouter" | awk '{print $1}')"
elif command -v shasum >/dev/null 2>&1; then
  expected="$(awk -v asset="$asset" '$2 == asset || $2 == "*" asset {print $1}' "$tmp_dir/SHA256SUMS")"
  actual="$(shasum -a 256 "$tmp_dir/subrouter" | awk '{print $1}')"
else
  echo "sha256sum or shasum is required" >&2
  exit 1
fi

checksum_count="$(printf '%s\n' "$expected" | awk 'NF {count++} END {print count + 0}')"
if [ "$checksum_count" != "1" ]; then
  echo "expected exactly one checksum for $asset, found $checksum_count" >&2
  exit 1
fi
if [ "$expected" != "$actual" ]; then
  echo "checksum mismatch for $asset" >&2
  exit 1
fi

# Staged beside its place and renamed over it, so a failure leaves the working program as it is.
binary_path="$install_dir/subrouter"
if [ -e "$binary_path" ] && [ ! -f "$binary_path" ]; then
  echo "install target is not a regular file: $binary_path" >&2
  exit 1
fi
mkdir -p "$install_dir"
staged_binary="$(mktemp "$install_dir/.subrouter.install.XXXXXX")"
install -m 0755 "$tmp_dir/subrouter" "$staged_binary"
if [ -n "$version_file" ]; then # staged first too, so a place that cannot be written stops the update
  if [ -e "$version_file" ] && [ ! -f "$version_file" ]; then
    echo "version file is not a regular file: $version_file" >&2
    exit 1
  fi
  mkdir -p "$(dirname "$version_file")"
  staged_version="$(mktemp "$version_file.XXXXXX")"
  printf 'v%s\n' "$version" >"$staged_version"
  chmod 0644 "$staged_version"
fi
mv -f "$staged_binary" "$binary_path"
staged_binary=""
if [ -n "$version_file" ]; then
  mv -f "$staged_version" "$version_file"
  staged_version=""
fi

# A program of the person's own that has the name of an alias stays, as it does with `subrouter install-daemon`.
is_ours() {
  if [ -L "$1" ]; then
    case "$(readlink "$1")" in subrouter|*/subrouter) return 0 ;; esac
  elif [ ! -e "$1" ]; then
    return 0
  fi
  [ -f "$1" ] && grep -Eq 'github.com/(discordwell|manaflow-ai)/subrouter/cmd/subrouter' "$1"
}
names="" others=""
if [ "$install_aliases" = "1" ]; then
  for name in sr cx; do
    if is_ours "$install_dir/$name"; then
      ln -sf "$binary_path" "$install_dir/$name"
      names="$names${names:+ and }$name"
    else
      others="$others $name"
    fi
  done
fi

echo "Subrouter $version is installed:"
echo "  $binary_path"
case "$names" in
  "") ;;
  *" and "*) echo "  $names beside it, two short names for the same program" ;;
  *) echo "  $names beside it, a short name for the same program" ;;
esac
for name in $others; do
  echo "$install_dir/$name is another program, and stays as it is. Say subrouter where a guide says $name."
done

# On Linux the last release went to ~/bin. Left there, that one would answer to sr, and its setup would put it back in the daemon's place.
older="$HOME/bin/subrouter"
if [ "$goos" = "linux" ] && [ "$binary_path" = "$HOME/.local/bin/subrouter" ] && [ -f "$older" ] && [ ! -L "$older" ] && is_ours "$older"; then
  ln -s "$binary_path" "$older.new"
  mv -f "$older.new" "$older"
  echo "$older was an older one, and leads to this one now."
fi

# The word that this person's shell finds the new program by.
word="$binary_path"
found="$(command -v subrouter 2>/dev/null || true)"
if [ "$found" = "$binary_path" ] || { [ -n "$found" ] && [ "$(readlink "$found" 2>/dev/null || true)" = "$binary_path" ]; }; then
  word=subrouter
elif [ -n "$found" ]; then
  echo "On your PATH another one comes first: $found"
else
  echo "$install_dir is not on your PATH, so type the whole name, or add it there."
fi
runs() { # the daemon that this program is for
  if [ "$goos" = "darwin" ]; then
    launchctl print "gui/$(id -u)/ai.manaflow.subrouter"
  elif [ "$(id -u)" = "0" ]; then
    systemctl is-active --quiet subrouter
  else
    XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}" systemctl --user is-active --quiet subrouter
  fi
}
if runs >/dev/null 2>&1; then
  echo "The daemon goes on in the build of before until it starts anew. To put this one in its place:"
else
  echo "Nothing runs yet, and nothing else was changed. Next:"
fi
if [ "$(id -u)" = "0" ]; then
  echo "  $word install-systemd    for a server of its own"
else
  echo "  $word setup"
fi

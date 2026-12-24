#!/usr/bin/env bash
# Bootstrap a subrouter server on an AWS Lightsail instance.
#
# By default the box is bound to its tailnet address and has NO public listener.
# Set SUBROUTER_PUBLIC_PORT to add the API-only TLS listener on every address.
# A laptop's daemon peers with the box there, pinning this box's certificate,
# over the tailnet and, once the firewall opens the port, over the internet:
#
#   sudo env SUBROUTER_PUBLIC_PORT=31416 bash /tmp/bootstrap.sh /tmp/subrouter
#   SUBROUTER_PUBLIC_PORT=off   ...   explicitly remove an existing one
#   (unset)                           leave whatever is configured alone
#
# SUBROUTER_BOX_NAME (default box) names the box: its Tailscale host name on the
# first `tailscale up`, and the name in the printed command for the laptop
# (`sr box add <name>`). It is a DNS label: lower-case letters, digits and
# hyphens, 63 at most.
#
# Run ON the instance. From the laptop, push-box.sh uploads the binary and this
# script, then runs it:
#   push-box.sh bootstrap <linux-binary> --host <ssh-target>
#
# Idempotent: re-running upgrades the binary and re-renders the unit. Tokens that
# were minted stay as they are, so a re-run does NOT invalidate configured
# clients. A box whose settings stand where they stood until December 2026 is
# refused before anything changes: `sr config import --write` moves them first.
# One exception: it refuses to upgrade an installed pre-isolation build to a
# post-isolation one (see the guard below); use deploy-box.sh ATTEST_FIRST=1.
#
# Adapted from the recipe that upstream's `sr server install` generates, with
# two deliberate changes:
#   1. The binary is uploaded, NOT fetched from the public install script, so
#      the box runs the build push-box.sh sends. Before PATCHES §107 that
#      script installed UPSTREAM's release, which lacks the startup guard that
#      makes a non-loopback bind refuse rather than serve unauthenticated
#      (PATCHES §12).
#   2. Health is polled on the tailnet address, not 127.0.0.1. With a tailnet
#      bind there is no loopback listener, so the upstream poll would hang.

set -euo pipefail

BINARY="${1:-/tmp/subrouter}"
PORT="${SUBROUTER_PORT:-31415}"
PUBLIC_PORT="${SUBROUTER_PUBLIC_PORT:-}"
BOX_NAME="${SUBROUTER_BOX_NAME:-box}"
# Test hook: prefixes the fixed paths this script touches. Empty in real use.
# install-systemd writes its own files, and the harness's fake binary honours
# the same prefix.
R="${BOOTSTRAP_TEST_ROOT:-}"
INSTALLED="$R/usr/local/bin/subrouter"
SR="$R/usr/local/bin/sr"
STATE_DIR="$R/var/lib/subrouter"
SESSIONS="$STATE_DIR/sessions.json"
LOCK="$R/run/lock/subrouter-deploy.lock"

die() { printf 'bootstrap: %s\n' "$*" >&2; exit 1; }
say() { printf '\n== %s\n' "$*"; }

[ "$(id -u)" -eq 0 ] || die "must run as root (install-systemd requires it); use sudo"
[ -f "$BINARY" ]     || die "binary not found at $BINARY"
# A Tailscale host name and the name of a box in config.json at once, so it is
# held to the narrower of the two.
case "$BOX_NAME" in
  ""|-*|*-|*[!a-z0-9-]*) die "SUBROUTER_BOX_NAME must be lower-case letters, digits and hyphens, and must not start or end with a hyphen; got '$BOX_NAME'. Nothing was changed." ;;
esac
[ "${#BOX_NAME}" -le 63 ] || die "SUBROUTER_BOX_NAME is longer than 63 characters. Nothing was changed."
case "$PUBLIC_PORT" in
  off|none|0) PUBLIC_PORT=off ;;
  *[!0-9]*) die "SUBROUTER_PUBLIC_PORT must be a port number, or 'off'; got '$PUBLIC_PORT'. Nothing was changed." ;;
esac

# Refuse to carry an existing box across the Codex credential-isolation
# boundary. A post-isolation build refuses every stored Codex record that a
# pre-isolation build wrote, and this script checks only /health: it would ship
# a box with the whole Codex pool refused, and nothing would say so. That
# upgrade needs the old daemon stopped while the records are attested, which is
# deploy-box.sh's ATTEST_FIRST=1 mode. The marker: every post-isolation build
# carries the attest-legacy verb, and none before it does.
if [ -f "$INSTALLED" ] && ! LC_ALL=C grep -aq attest-legacy "$INSTALLED" &&
  LC_ALL=C grep -aq attest-legacy "$BINARY" && [ "${ALLOW_UNATTESTED_UPGRADE:-0}" != 1 ]; then
  die "the installed binary predates Codex credential isolation and $BINARY does not.
       Upgrade with deploy-box.sh instead: with ATTEST_FIRST=1 it attests the Codex
       store with the old daemon stopped. From the laptop:
         ATTEST_FIRST=1 push-box.sh deploy <binary> --host <ssh-target>
       Set ALLOW_UNATTESTED_UPGRADE=1 to install it anyway, then attest by hand."
fi

# One deploy or bootstrap at a time: both replace the binary and restart the
# service. The same lock as deploy-box.sh's, whose comment says why only root
# writes it.
command -v flock >/dev/null 2>&1 ||
  die "flock (util-linux) is needed to keep a bootstrap and a deploy apart. Nothing was changed."
{ : >>"$LOCK" && chmod 0644 "$LOCK" && exec 9<"$LOCK"; } 2>/dev/null ||
  die "cannot open the deploy lock $LOCK. Nothing was changed."
flock -n 9 ||
  die "a deploy or another bootstrap is running ($(cat "$LOCK" 2>/dev/null)). Let it end, then run this again. Nothing was changed."
printf 'bootstrap.sh, pid %s\n' "$$" >"$LOCK"

say "1/7 tailscale"
if ! command -v tailscale >/dev/null 2>&1; then
  curl -fsSL https://tailscale.com/install.sh | sh
fi
# --ssh lets us reach the box over the tailnet, which is what makes it safe to
# close port 22 afterwards. Interactive on first run: it prints an auth URL.
# --hostname only on that first run: a re-run never renames a box peers know.
if ! tailscale status >/dev/null 2>&1; then
  say "    tailscale needs authentication -- follow the URL it prints"
  tailscale up --ssh --hostname "$BOX_NAME"
fi
TSIP="$(tailscale ip -4 | head -1)"
[ -n "$TSIP" ] || die "no tailnet IPv4 address; is 'tailscale up' complete?"
printf '    tailnet address: %s\n' "$TSIP"

say "2/7 install binary as /usr/local/bin/subrouter (+ sr symlink)"
# Staged and checked beside the installed binary, then renamed over it: a build
# for the wrong architecture, or one without the guard below, must be refused
# before it replaces a working one.
STAGE="$INSTALLED.stage"
install -m 0755 "$BINARY" "$STAGE"
if ! "$STAGE" --help >/dev/null 2>&1; then
  rm -f "$STAGE"
  die "$BINARY does not run here. Build it for this box's architecture, $(uname -m)
       (GOARCH=arm64 for aarch64, amd64 for x86_64). Nothing was installed."
fi

# Refuse an unpatched build rather than discover it at bind time.
#
# Uses `grep -a`, NOT `strings`: binutils is absent from a stock Lightsail
# Ubuntu image, so the strings version of this check died with "binary lacks the
# guard" on a perfectly good binary -- a false security failure that reads as
# "you built from the wrong branch". LC_ALL=C keeps grep from treating the
# binary as invalid text in a UTF-8 locale.
if ! LC_ALL=C grep -aq "refusing to bind" "$STAGE"; then
  rm -f "$STAGE"
  die "this binary lacks the non-loopback admin-token guard -- it was built from
       upstream. Build it from this fork (GOOS=linux go build ./cmd/subrouter)
       and retry. Nothing was installed."
fi
# It refuses a box whose settings it would not read, before it takes the place
# of the build that reads them.
if ! REFUSED="$("$STAGE" install-systemd --dry-run 2>&1 >/dev/null)"; then
  rm -f "$STAGE"
  die "$REFUSED
       Nothing was installed."
fi
mv -f "$STAGE" "$INSTALLED"
# argv[0] selects the CLI surface (main.go: filepath.Base(os.Args[0])), so the
# `sr` name is not cosmetic -- install-systemd is only reachable through it.
ln -sf "$INSTALLED" "$SR"

say "3/7 the service's user, its folder and the tokens"
# Tokens before the address: the daemon refuses an address that other machines
# reach while no token is good on it (2026-08-13: a tailnet bind without one
# served every pooled subscription to any host the ACLs admit).
"$SR" install-systemd --start=false

on_box() { SUBROUTER_STATE_DIR="$STATE_DIR" "$@"; }
# The laptop gets two tokens of its own, which can be revoked without touching
# anybody else's. A token is shown once, so a re-run shows none.
mint() { # name role
  local token
  token="$(on_box "$INSTALLED" token mint "$1" --role "$2" --sessions "$SESSIONS" 2>/dev/null | grep -o 'srk_[^ ]*' | sed -n 1p)" || token=""
  printf '%s' "${token:-shown when it was minted. For a new one: subrouter token revoke $1 --sessions $SESSIONS, then token mint $1 --role $2 with the same --sessions}"
}
# A run that ends before it has shown them takes back those that it made, so
# that the next one makes new ones and shows them.
UNSHOWN=""
take_back() {
  local name
  for name in $UNSHOWN; do on_box "$INSTALLED" token revoke "$name" --sessions "$SESSIONS" >/dev/null 2>&1 || true; done
}
trap take_back EXIT
TURNS_TOKEN="$(mint laptop peer)"
case "$TURNS_TOKEN" in srk_*) UNSHOWN=laptop ;; esac
COMMANDS_TOKEN="$(mint laptop-commands admin)"
case "$COMMANDS_TOKEN" in srk_*) UNSHOWN="$UNSHOWN laptop-commands" ;; esac

say "4/7 config.json, and the systemd unit bound to $TSIP:$PORT"
# The public listener, if one is wanted. Bound to 0.0.0.0 because that is the
# entire point -- it is reached from off-tailnet. The PRIVATE address stays
# $TSIP and step 6 asserts it. An unset SUBROUTER_PUBLIC_PORT leaves whatever is
# configured alone.
#
# On a box from before config.json the unit's arguments name the address too, and
# its supervisor opens what stands there, whatever the file says.
public_port() { sed -n 's/.*"public_listen": *"[^"]*:\([0-9]\{1,\}\)".*/\1/p' "$STATE_DIR/config.json" | head -1; }
EXTRA="$(sed -n 's/^SUBROUTER_EXTRA_ARGS=//p' "$R/etc/default/subrouter" 2>/dev/null | head -1)" || EXTRA=""
EXTRA="${EXTRA#\"}"; EXTRA="${EXTRA%\"}"
BEFORE="$(public_port) $(printf '%s\n' "$EXTRA" | sed -nE 's/.*--?public-addr[= ][^ ]*:([0-9]+).*/\1/p')"
UNIT=(--addr "$TSIP:$PORT")
case "$PUBLIC_PORT" in
  "")  printf '    public listener: leaving existing configuration untouched\n' ;;
  off) on_box "$SR" config unset public_listen >/dev/null
       UNIT+=(--extra-args "$(printf '%s\n' "$EXTRA" | sed -E 's/(^| )--?public-addr[= ][^ ]+//')")
       printf '    public listener: REMOVING\n' ;;
  *)   on_box "$SR" config set public_listen "0.0.0.0:$PUBLIC_PORT" >/dev/null
       UNIT+=(--extra-args "$(printf '%s\n' "$EXTRA" | sed -E "s/(--?public-addr[= ])[^ ]+/\\10.0.0.0:$PUBLIC_PORT/")")
       printf '    public listener: 0.0.0.0:%s (API only; admin stays on %s until `sr config set public_admin true`)\n' "$PUBLIC_PORT" "$TSIP" ;;
esac
# Writes listen to config.json too, and starts the service.
"$SR" install-systemd "${UNIT[@]}"

# Ubuntu's own updates run needrestart, which restarts each service that still
# runs a file that was replaced, as the supervisor does after a deploy (PATCHES
# §168). deploy-box.sh writes the same file.
needrestart_conf() {
  cat <<'EOF'
# Written by bootstrap.sh and deploy-box.sh (PATCHES §168). The system's own
# updates don't restart the router or Tailscale: that took the router away for
# two minutes in the middle of its work. A deploy restarts it.
$nrconf{override_rc}{qr(^subrouter)} = 0;
$nrconf{override_rc}{qr(^tailscaled)} = 0;
EOF
}
NEEDRESTART="$R/etc/needrestart/conf.d/50-subrouter.conf"
if [ -d "$R/etc/needrestart" ] && ! needrestart_conf | cmp -s - "$NEEDRESTART"; then
  if mkdir -p "${NEEDRESTART%/*}" && needrestart_conf >"$NEEDRESTART"; then
    printf '    the system updates leave the router alone (%s)\n' "$NEEDRESTART"
  else
    printf '    WARNING: could not write %s, so a system update may restart the router\n' "$NEEDRESTART"
  fi
fi

# install-systemd already tried to start it and the guard may have stopped it, so
# the restart counter can be exhausted; clear it or the restart is a no-op.
systemctl reset-failed subrouter.service subrouter.socket 2>/dev/null || true
systemctl restart subrouter.service

say "5/7 wait for health on the tailnet address"
i=0
until curl -fsS "http://$TSIP:$PORT/_subrouter/health" >/dev/null 2>&1; do
  i=$((i+1))
  [ "$i" -ge 30 ] && die "health never came up; check: journalctl -u subrouter -n 50"
  sleep 1
done
printf '    healthy after %ss\n' "$i"

say "6/7 the ADMIN surface is not exposed"
# This assertion does NOT become conditional on the public listener. The private
# port carries admin -- accounts, drain, transcripts, credential minting, and a
# loopback bypass that skips the token check entirely -- and must be tailnet-only
# whether or not an API-only public listener exists beside it. Relaxing it
# because "we expose a port now" is precisely the conflation the two-listener
# split exists to prevent.
# A POSITIVE assertion -- every listener on $PORT must be exactly $TSIP:$PORT --
# rather than a denylist of wildcard spellings.
#
# The denylist this replaces grepped for `0.0.0.0:$PORT` and `[::]:$PORT`, and a
# wildcard bind does not necessarily render as either: ss prints a dual-stack
# wildcard as `*:31415`. So the check passed while the admin surface was bound to
# the world, and printed a line saying it was confirmed tailnet-only. Enumerating
# the ways an address can be spelled fails open; naming the one address allowed
# fails closed.
BAD_BINDS="$(ss -ltn 2>/dev/null | awk -v suffix=":$PORT" '$4 ~ suffix"$" {print $4}' \
  | grep -vx "$TSIP:$PORT" || true)"
if [ -n "$BAD_BINDS" ]; then
  die "port $PORT carries the admin surface and is bound to: $BAD_BINDS
       -- expected $TSIP:$PORT only"
fi
printf '    confirmed: admin port %s is bound to %s only\n' "$PORT" "$TSIP"

# What IS allowed to be wildcard-bound is the public API port, and only that one.
#
# The effective port is read back from config.json rather than from
# $PUBLIC_PORT, because the three input cases (set / off / unset-and-preserved)
# do not all name it: a re-run that preserves an existing listener still has to
# print its pin, and inferring "no listener" from an unset variable would skip
# exactly that case.
PUBLIC_URL=""
FINGERPRINT=""
listens_on() { ss -ltn 2>/dev/null | awk '{print $4}' | grep ":$1\$" >/dev/null; }
# [^ ]* rather than [^:]*, so the port is the digits after the LAST colon: an
# IPv6 bind such as `[::]:31416` has colons inside the address, and
# a pattern that stops at the first one yields NOTHING -- which this script would
# then read as "no public listener" while one is running, skipping both the bind
# check and the pin.
EFFECTIVE_PUBLIC_PORT="$(public_port)"
# The port says whether it is closed, and not the file or the unit.
for old in ${PUBLIC_PORT:+$BEFORE}; do
  if [ "$old" != "$EFFECTIVE_PUBLIC_PORT" ] && listens_on "$old"; then
    die "port $old was the public listener's and is still open. Close it in the firewall, then look who holds it: ss -ltnp"
  fi
done
if [ -n "$EFFECTIVE_PUBLIC_PORT" ]; then
  # Same field-suffix match, for the same reason: any address is acceptable here,
  # so this only asks whether SOMETHING is listening on the port.
  # grep reads to EOF: under pipefail, `| grep -q` can report a match as a
  # failure when awk is still writing (SIGPIPE).
  if ! listens_on "$EFFECTIVE_PUBLIC_PORT"; then
    die "public listener is configured on $EFFECTIVE_PUBLIC_PORT but nothing is bound there;
         check: journalctl -u subrouter -n 50"
  fi
  printf '    confirmed: public API port %s is listening\n' "$EFFECTIVE_PUBLIC_PORT"

  say "7/7 certificate pin"
  # Read AFTER the daemon has started, deliberately. The daemon generates the
  # identity as the unprivileged user it runs as; if this script generated it
  # first, as root, the files would be 0600 root-owned and the daemon could not
  # read them -- and LoadOrCreateBoxIdentity refuses an unreadable identity
  # rather than replacing one every peer has pinned, so it would fail to start.
  # `fingerprint` is read-only for that reason and cannot cause it either way.
  FINGERPRINT="$("$INSTALLED" fingerprint --sessions "$SESSIONS")" \
    || die "could not read the certificate pin; peers cannot be configured without it"
  # Only for the printed URL. Under set -e a failed lookup would end the run
  # here, silently, before the laptop configuration is printed.
  PUBLIC_IP="$(curl -fsS --max-time 10 https://checkip.amazonaws.com 2>/dev/null | tr -d '[:space:]')" || PUBLIC_IP=""
  PUBLIC_URL="https://${PUBLIC_IP:-<public-ip>}:$EFFECTIVE_PUBLIC_PORT"
  printf '    pin: %s\n' "$FINGERPRINT"
else
  say "7/7 certificate pin -- skipped, no public listener"
fi

cat <<EOF

== done

Server:          http://$TSIP:$PORT
Turns token:     $TURNS_TOKEN
Commands token:  $COMMANDS_TOKEN
EOF
UNSHOWN=""

if [ -n "$FINGERPRINT" ]; then
cat <<EOF

== the laptop

Put each token into a file of its own, and tell the laptop's daemon of the box.
Turns go there from then on, and sr gives the box commands through that daemon.
The laptop needs a remote.key (PATCHES §17). Without the key, sr answers
'unknown account command "box"', as to a typo.

  sr box add $BOX_NAME --address '$PUBLIC_URL' \\
    --pin '$FINGERPRINT' \\
    --near '$TSIP' \\
    --token-file <file> --admin-token-file <file>

  Public URL:  $PUBLIC_URL
  Pin:         $FINGERPRINT

The tailnet goes FIRST; the public address is for when the tailnet is
unavailable -- a VPN kill switch, for instance, blocks it while leaving
everything else routed. For a box on the tailnet alone, give
--address 'https://$TSIP:$EFFECTIVE_PUBLIC_PORT' and no --near.

The pin is not decoration. There is no CA behind this certificate, so the
fingerprint IS the trust decision: without it the laptop refuses to connect
rather than trusting whatever it is handed.

LAST, and only once the above is verified end to end, open the port:
  Lightsail console > Networking > IPv4 Firewall > add TCP $EFFECTIVE_PUBLIC_PORT.

That step is the irreversible one. Scanners find an open port within hours and
it cannot be un-found, so leave it until the pin and the 404s on every admin
path have all been confirmed from off-tailnet.
EOF
else
cat <<EOF

== the laptop

It reaches a box at the box's TLS listener, which this box does not have. To add
it, from the laptop:
  SUBROUTER_PUBLIC_PORT=31416 push-box.sh bootstrap <linux-binary> --host <ssh-target>
EOF
fi

cat <<EOF

Two things a new box does only when it is told to, each on the box:
  sr config set start_codex_weeks true   start a Codex week that has not begun
  sr config set claim_resets true        claim a saved reset when the pool is short

A new box's pool is empty. Read ops/deploy/lightsail/README.md before moving
an account to it: a move is a cutover, not a copy, and doing it wrong costs an
interactive re-login per account.

Only after the tailnet path is confirmed working, close public SSH:
  Lightsail console > Networking > delete the SSH (22) rule.
  You will still reach the box via 'ssh ubuntu@$BOX_NAME' over the tailnet.
EOF

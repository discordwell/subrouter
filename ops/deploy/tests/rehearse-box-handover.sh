#!/usr/bin/env bash
# Rehearse the box's handover (PATCHES §151.3) under a real systemd, in a
# throwaway Docker container and nowhere else:
#
#   bash ops/deploy/tests/rehearse-box-handover.sh <old-linux-build> <new-linux-build>
#
# Both are builds for Docker's own architecture: <old> sets the box up, so it is
# 988a3462 or older (its install-systemd takes the tokens), and <new> is from this tree. The container is Ubuntu 24.04 with systemd, as a box
# is, set up by <old>'s install-systemd on 127.0.0.1:31415 and 0.0.0.0:31416,
# with one made-up Codex account and a made-up provider. It reaches no network.
# <old> may be from before config.json and go by its environment. The box has the
# file beside it, as each box has since its settings were moved there.
#
# Eight clients ask both listeners on new connections throughout, and a turn
# that is refused is sent again after 20 ms. Beside them each deploy meets one
# silent turn and one streaming turn on each listener. Each step prints the
# longest any client waited for an answer, and every error a client saw. A
# reload may show none. Where a plain process or a bridge is told to stop, a
# connection it had just accepted is closed unanswered (net/http's Shutdown
# reads no first request), so those steps may show a few hang-ups.
#   0. before    the last deploy-box.sh of the old build's tree, when
#                BEFORE_SCRIPT names it (BEFORE_GRACE seconds of drain, default 60)
#   1. move      the old plain unit to the supervised one
#   2. upgrade   a supervised box takes another build
#   3. bad       a build that crashes, one whose supervisor crashes, and a
#                deploy killed half way
#   4. back      PLAIN=1, and an old build
#   5. the rest  an edited environment, a killed worker, a reboot
#   6. tokens    a box whose environment has no shared token any more
#   7. the file  a worker of <new> under the supervisor of <old>, a restart, back to <old>, and forth
#   8. the door  bootstrap.sh closes the public address, and opens it again
#   9. the unit  of a new install, which runs the supervisor by itself: a build, and a restart
# One PASS or FAIL per check, and one REHEARSAL line. KEEP=1 keeps the container.
set -uo pipefail
[ $# = 2 ] || { sed -n '2,8p' "$0" >&2; exit 2; }
HERE=$(cd "$(dirname "$0")" && pwd -P)
DEPLOY="$HERE/../lightsail/deploy-box.sh"
OLD=$1 NEW=$2 NAME="sr-handover-$$" IMAGE=subrouter-box-rehearsal
FAILS=0
OLD_SHAPE=plain; LC_ALL=C grep -aq SUBROUTER_PUBLIC_LISTEN_FD "$OLD" && OLD_SHAPE=supervised

docker build -q -t "$IMAGE" - >/dev/null <<'DOCKERFILE' || exit 2
FROM ubuntu:24.04
RUN apt-get update -q && DEBIAN_FRONTEND=noninteractive apt-get install -yq --no-install-recommends \
  systemd systemd-sysv dbus curl sudo python3 iproute2 procps util-linux openssl >/dev/null && \
  useradd -m -s /bin/bash deployer && echo 'deployer ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/deployer
CMD ["/sbin/init"]
DOCKERFILE
docker run -d --name "$NAME" --network none --privileged --cgroupns=private --tmpfs /run --tmpfs /run/lock "$IMAGE" >/dev/null || exit 2
docker version --format 'Docker on Linux {{.Server.KernelVersion}}, {{.Server.Arch}}'
trap '[ -n "${KEEP:-}" ] || docker rm -f "$NAME" >/dev/null' EXIT

in_box() { docker exec -i "$NAME" "$@"; }
sh_box() { docker exec -i "$NAME" bash -c "$1"; }
check() { # what, then a command
  local what=$1; shift
  if "$@"; then echo "  PASS $what"; else echo "  FAIL $what"; FAILS=$((FAILS + 1)); fi
}
until_true() { # seconds, then a command for the box
  for _ in $(seq 1 "$1"); do sh_box "$2" >/dev/null 2>&1 && return 0; sleep 1; done
  return 1
}
until_true 60 'systemctl is-system-running | grep -E "running|degraded"' || { echo "systemd never came up in the container"; exit 2; }

# Another build of the same code, and three that are bad in their own way. The
# deploy script tells builds apart by words it finds in them.
docker cp -q "$OLD" "$NAME:/root/old"; docker cp -q "$NEW" "$NAME:/root/new"
docker cp -q "$DEPLOY" "$NAME:/root/deploy-box.sh"; docker cp -q "$HERE/box_rehearsal.py" "$NAME:/root/box.py"
[ -z "${BEFORE_SCRIPT:-}" ] || docker cp -q "$BEFORE_SCRIPT" "$NAME:/root/before.sh"
sh_box '
set -e
echo "127.0.0.1 $(hostname)" >> /etc/hosts
cd /root && chmod 755 /root old new && cp new new2 && echo again >> new2
printf "#!/bin/sh\n# attest-legacy SUBROUTER_PUBLIC_LISTEN_FD SUBROUTER_SUPERVISOR_PID\nexit 1\n" > crashes
printf "#!/bin/sh\n# attest-legacy SUBROUTER_PUBLIC_LISTEN_FD SUBROUTER_SUPERVISOR_PID\n[ \"\$1\" = supervise ] && exit 1\nexec /usr/local/lib/subrouter-new \"\$@\"\n" > no-supervisor
install -m 755 new /usr/local/lib/subrouter-new # the unit cannot see /root
chmod 755 crashes no-supervisor
ln -s old sr
printf "%s\n" admin-token import-token proxy-token | ./sr install-systemd --addr 127.0.0.1:31415 --start=false \
  --admin-token-stdin --account-import-token-stdin --proxy-token-stdin \
  --extra-args "--public-addr 0.0.0.0:31416 --codex-upstream http://127.0.0.1:9000/backend-api/codex --fetch-usage=false --public-rate-limit observe"
printf "%s\n" SUBROUTER_PUBLIC_ADMIN=1 SUBROUTER_STUCK_AFTER=20s SUBROUTER_SELF_START_WEEK=0 HTTPS_PROXY=http://127.0.0.1:1 >> /etc/default/subrouter
python3 box.py account /var/lib/subrouter/codex/accounts
printf "{\n  \"public_listen\": \"0.0.0.0:31416\",\n  \"public_admin\": true,\n  \"turns\": 50\n}\n" > /var/lib/subrouter/config.json
chown -R subrouter:subrouter /var/lib/subrouter && chmod 600 /var/lib/subrouter/codex/accounts/*.json /var/lib/subrouter/config.json
systemd-run -q --unit=provider python3 /root/box.py upstream
systemctl enable -q subrouter.socket subrouter.service && systemctl start subrouter.socket subrouter.service
' || { echo "the box could not be set up"; exit 2; }
until_true 60 'curl -fs -m 2 http://127.0.0.1:31415/_subrouter/health && curl -fsk -m 2 https://127.0.0.1:31416/_subrouter/health' ||
  { sh_box 'journalctl -u subrouter -n 30 --no-pager'; echo "the old build never served"; exit 2; }

# The clients have a token of their own, as the laptop and the other box have.
sh_box '/root/old token mint clients --role peer --sessions /var/lib/subrouter/sessions.json | grep -o "srk_[^ ]*" > /tmp/turns-token
  chown subrouter:subrouter /var/lib/subrouter/access-tokens.json; [ -s /tmp/turns-token ]' || { echo "no token for the clients"; exit 2; }

shape() { sh_box 'curl -fs --unix-socket /var/lib/subrouter/supervisor.sock http://x/_subrouter/supervisor-status >/dev/null && echo supervised || echo plain'; }
runs() { # build -> it is the installed one, and the one that serves
  sh_box "want=\$(sha256sum < /root/$1); [ \"\$(sha256sum < /usr/local/bin/subrouter)\" = \"\$want\" ] || exit 1
    pid=\$(curl -fs --unix-socket /var/lib/subrouter/supervisor.sock http://x/_subrouter/supervisor-status | python3 -c 'import json,sys; print(json.load(sys.stdin)[\"active_worker\"][\"pid\"])' 2>/dev/null || systemctl show subrouter -p MainPID --value)
    [ \"\$(sha256sum < /proc/\$pid/exe)\" = \"\$want\" ]"
}
deploy() { # build, then variables for the script
  local build=$1; shift
  docker exec -i -u deployer "$NAME" bash -c "cp /root/$build /tmp/build && env READY_WAIT_SECS=20 ${*:-A=} bash ${SCRIPT:-/root/deploy-box.sh} \$(sha256sum /tmp/build | cut -d' ' -f1) - /tmp/build"
}

# step <name> <a command that deploys> -> runs it under load, and says what the
# clients saw. Leaves the results in $T.
T=$(mktemp -d)
step() {
  local name=$1; shift
  echo "== $name"
  sh_box 'rm -f /tmp/stop /tmp/finish /tmp/load.json /tmp/hold.json
    systemd-run -q --unit=load-$RANDOM python3 /root/box.py load /tmp/load.json /tmp/stop
    systemd-run -q --unit=hold-$RANDOM python3 /root/box.py hold /tmp/hold.json /tmp/finish'
  sleep 3
  "$@" > "$T/deploy.log" 2>&1; RC=$?
  sleep 2
  sh_box 'touch /tmp/stop'; until_true 60 '[ -s /tmp/load.json ]' || echo "  the load never ended"
  sh_box 'cat /tmp/load.json' > "$T/load.json"
  python3 - "$T/load.json" "$name" <<'PY'
import json, sys
for port, r in sorted(json.load(open(sys.argv[1])).items()):
    errors = ", ".join("%d %s from %s to %s" % (len(at), kind, at[0], at[-1]) for kind, at in r["errors"].items())
    print("  :%s  longest wait %d ms, %d answered, errors: %s" % (port, r["longest_wait_ms"], r["answered"], errors or "none"))
PY
}
finish_streams() { sh_box 'touch /tmp/finish'; until_true "${1:-60}" '[ -s /tmp/hold.json ]'; sh_box 'cat /tmp/hold.json' > "$T/hold.json"; cat "$T/hold.json" | sed 's/^/  held turns: /'; echo; }
# under <hang-ups allowed> -> nobody waited over WAIT_MAX, or saw any other error.
under() {
  python3 - "$T/load.json" "$WAIT_MAX" "$1" <<'PY'
import json, sys
doors = json.load(open(sys.argv[1])).values()
hangups = sum(len(r["errors"].pop(kind, [])) for r in doors for kind in ("RemoteDisconnected", "ConnectionResetError", "SSLEOFError"))
sys.exit(hangups > int(sys.argv[3]) or any(r["errors"] or r["longest_wait_ms"] > int(sys.argv[2]) for r in doors))
PY
}
held() { python3 -c 'import json,sys; h=json.load(open(sys.argv[1])); sys.exit(not all(eval(sys.argv[3], {"r": r}) for k, r in h.items() if k.endswith(sys.argv[2])))' "$T/hold.json" "$1" "$2"; }
said() { grep -E -- "$1" "$T/deploy.log" >/dev/null || { tail -40 "$T/deploy.log" | sed 's/^/    /'; return 1; }; }
rc() { [ "$RC" = "$1" ] || { tail -40 "$T/deploy.log" | sed 's/^/    /'; return 1; }; }
shaped() { [ "$(shape)" = "$1" ]; }
answered_within() { python3 -c 'import json,sys; sys.exit(any(r["longest_wait_ms"] > int(sys.argv[2]) for r in json.load(open(sys.argv[1])).values()))' "$T/load.json" "$1"; }
no_bridge() { until_true 60 '! systemctl list-units --plain --no-legend "subrouter-bridge-*" | grep .'; }
WAIT_MAX=${WAIT_MAX:-3000}

step "quiet: nothing is deployed" sleep 15
finish_streams

if [ -n "${BEFORE_SCRIPT:-}" ]; then
  SCRIPT=/root/before.sh step "0. before: the old script, with a silent turn open" deploy old DRAIN_GRACE_SECONDS="${BEFORE_GRACE:-60}"
  finish_streams
  until_true 60 'curl -fs -m 2 http://127.0.0.1:31415/_subrouter/health'
fi

step "1. move: the plain unit to the supervised one" deploy new DRAIN_GRACE_SECONDS=30
check "the deploy says OK" said "DEPLOY OK"
check "the box is supervised" shaped supervised
check "the deploy read the new process's log" said "public admin: ON"
check "the old build is asked with the admin token" said "before the swap: 1   .asked by the admin token"
check "the new build is asked over control.sock" said "asked by control.sock -> 200"
check "the new build serves" runs new
check "nobody waited over $WAIT_MAX ms or was turned away" under 5
finish_streams
check "the bridge is gone" no_bridge

cuts() { sh_box 'journalctl -u subrouter --no-pager | grep -c "stuck request cut"'; }
CUTS=$(cuts) # an <old> that cuts them too has done so in step 1
step "2. upgrade: another build on a supervised box" deploy new2
check "the deploy says OK" said "DEPLOY OK"
check "the deploy read the new worker's log" said "public admin: ON"
check "both builds are asked over control.sock" said "before the swap: 1   .asked by control.sock"
check "and the new one answers there" said "asked by control.sock -> 200"
check "the new build serves" runs new2
check "nobody waited over $WAIT_MAX ms or was turned away" under 0
sleep 25
finish_streams
check "each silent turn was cut, with a 502 that says why" held stuck 'r.get("status") == 502 and r.get("reason") == "stuck_in_drain"'
check "each streaming turn ended whole" held stream 'r.get("complete") and r["parts"] > 40'
check "each cut turn is in the journal once" [ "$(cuts)" = $((CUTS + 2)) ]
sh_box 'journalctl -u subrouter --no-pager -o cat | grep "stuck request cut"' | sed 's/^/  journal: /'
check "the old worker is gone" until_true 90 '[ "$(pgrep -fc "[s]ubrouter serve")" = 1 ]'
MAIN=$(sh_box 'systemctl show subrouter -p MainPID --value')
check "the supervisor goes on in the new build by itself" until_true 60 "[ \"\$(sha256sum < /proc/$MAIN/exe)\" = \"\$(sha256sum < /root/new2)\" ]"
check "and systemd still has the same process" sh_box "[ \"\$(systemctl show subrouter -p MainPID --value)\" = $MAIN ] && [ \"\$(systemctl is-active subrouter)\" = active ]"
step "2b. a killed worker, after that" sh_box 'kill -9 $(pgrep -f "[s]ubrouter serve"); sleep 5'
check "another one serves" runs new2
finish_streams

step "3a. bad: a build that crashes, on a supervised box" deploy crashes
check "the deploy fails" rc 1
check "the last good build is installed and serves" runs new2
check "nobody waited over $WAIT_MAX ms or was turned away" under 0
finish_streams

step "4a. back: PLAIN=1" deploy new PLAIN=1 DRAIN_GRACE_SECONDS=30
check "the deploy says OK" said "DEPLOY OK"
check "the box is plain" shaped plain
check "the build serves" runs new
check "the new build is asked over control.sock, and no bridge or old worker" said "asked by control.sock -> 200"
check "nobody waited over $WAIT_MAX ms or was turned away" under 5
finish_streams

step "3b. bad: a build that crashes, on a plain box" deploy crashes
check "the deploy fails before anything stops" said "nothing was stopped"
check "the last good build is installed and serves" runs new
check "nobody waited over $WAIT_MAX ms or was turned away" under 0
finish_streams

step "3c. bad: a build whose supervisor crashes" deploy no-supervisor DRAIN_GRACE_SECONDS=30
check "the deploy fails" rc 1
check "the bridge came up, and the supervisor did not" said "did not come up supervised"
check "the box is plain again" shaped plain
check "the last good build is installed and serves" runs new
# The failed unit took its socket with it, so the box refuses for about a second.
check "nobody waited over $WAIT_MAX ms" answered_within "$WAIT_MAX"
finish_streams
check "every bridge is gone" no_bridge

kill_half_way() {
  deploy new DRAIN_GRACE_SECONDS=300 &
  until_true 60 'grep -l "bridge takes every new" /home/deployer/.subrouter/transitions/*.log | xargs -r ls -t | head -1 | xargs -I{} sh -c "! test -e \$(echo {} | sed s/log\$/rc/)"'
  sh_box 'pkill -9 -u deployer; sleep 1; true'
  wait $!
}
step "3d. bad: the deploy is killed while the old process drains" kill_half_way
check "nobody waited over $WAIT_MAX ms or was turned away" under 5
finish_streams
step "    and is run again" deploy new DRAIN_GRACE_SECONDS=60
check "the deploy says OK" said "DEPLOY OK"
check "the box is supervised" shaped supervised
check "nobody waited over $WAIT_MAX ms or was turned away" under 5
finish_streams

step "4b. back: an old build" deploy old DRAIN_GRACE_SECONDS=30
check "the deploy says OK" said "DEPLOY OK"
check "the box has the shape that the old build can hold" shaped "$OLD_SHAPE"
check "the old build serves" runs old
check "nobody waited over $WAIT_MAX ms or was turned away" under 5
finish_streams

step "5a. RESTART_SUPERVISOR=1, after a move" bash -c "$(declare -f deploy); NAME=$NAME; deploy new DRAIN_GRACE_SECONDS=30 && deploy new2 RESTART_SUPERVISOR=1 DRAIN_GRACE_SECONDS=30"
check "the deploy says OK" said "DEPLOY OK"
check "the supervisor itself is the new build" sh_box '[ "$(sha256sum < /proc/$(systemctl show subrouter -p MainPID --value)/exe)" = "$(sha256sum < /root/new2)" ]'
check "nobody waited over $WAIT_MAX ms or was turned away" under 5
finish_streams

edit_and_reload() { sh_box 'echo SUBROUTER_REHEARSAL=edited >> /etc/default/subrouter && systemctl reload subrouter'; }
step "5b. an edited environment file, and systemctl reload" edit_and_reload
worker_env() { sh_box 'pid=$(curl -fs --unix-socket /var/lib/subrouter/supervisor.sock http://x/_subrouter/supervisor-status | python3 -c "import json,sys; print(json.load(sys.stdin)[\"active_worker\"][\"pid\"])"); tr "\0" "\n" < /proc/$pid/environ | grep -x SUBROUTER_REHEARSAL=edited >/dev/null'; }
check "the worker has it" worker_env
check "nobody waited over $WAIT_MAX ms or was turned away" under 0
finish_streams

kill_worker() { sh_box 'pid=$(curl -fs --unix-socket /var/lib/subrouter/supervisor.sock http://x/_subrouter/supervisor-status | python3 -c "import json,sys; print(json.load(sys.stdin)[\"active_worker\"][\"pid\"])"); kill -9 $pid; sleep 8'; }
MAIN=$(sh_box 'systemctl show subrouter -p MainPID --value')
step "5c. the worker is killed, as the kernel does for memory" kill_worker
check "the supervisor replaced it and stayed" sh_box "[ \"\$(systemctl show subrouter -p MainPID --value)\" = $MAIN ]"
check "the new worker has the edited environment" worker_env
sh_box 'touch /tmp/finish'

echo "== 5d. a reboot"
docker restart "$NAME" >/dev/null
check "the box comes back" until_true 90 'curl -fs -m 2 http://127.0.0.1:31415/_subrouter/health && curl -fsk -m 2 https://127.0.0.1:31416/_subrouter/health'
check "the box is supervised" shaped supervised

echo "== 6. the shared tokens leave the environment"
sh_box 'sed -i "/_TOKEN=/d" /etc/default/subrouter; ! grep -q TOKEN /etc/default/subrouter'
deploy new2 > "$T/deploy.log" 2>&1; RC=$?
check "the deploy says OK" said "DEPLOY OK"
check "the new build is asked over control.sock" said "asked by control.sock -> 200"
check "a peer's token opens the public listener" said "usage-status . a peer token -> 200"
sh_box '. /etc/default/subrouter; sudo -u subrouter /usr/local/bin/subrouter token list --sessions "$SUBROUTER_SESSIONS"' > "$T/tokens" 2>&1
check "each deploy revoked its own" sh -c 'grep -q "deploy-check.*revoked" "$1" && ! grep deploy-check "$1" | grep -v revoked' sh "$T/tokens"
check "root's own commands find the service's daemon" sh_box 'cd /root && env -i HOME=/root PATH="$PATH" /usr/local/bin/subrouter config | grep -E "^public_listen +0.0.0.0:31416 +config.json"'
check "another user's do not" sh_box 'cd / && ! sudo -u deployer curl -fs -m 5 --unix-socket /var/lib/subrouter/control.sock http://x/_subrouter/health'
deploy old > "$T/deploy.log" 2>&1; RC=$?
check "a build from before control.sock is refused there" said "is from before control.sock, so step 6 could not check"
check "the last good build serves" runs new2

echo "== 7. config.json, under the supervisor of the old build"
in_box python3 - <<'PY'
p = "/etc/default/subrouter"
lines = [l for l in open(p) if not l.startswith("SUBROUTER_PROXY_TOKEN=")]
open(p, "w").write("".join(lines) + "SUBROUTER_PROXY_TOKEN=proxy-token\nSUBROUTER_ADMIN_TOKEN=admin-token\n") # <old> asks for them
PY
{ deploy old RESTART_SUPERVISOR=1 DRAIN_GRACE_SECONDS=30 && deploy new; } > "$T/deploy.log" 2>&1; RC=$?
check "both deploys say OK" rc 0
[ "$OLD_SHAPE" = plain ] || check "the supervisor is the old build" sh_box '[ "$(sha256sum < /proc/$(systemctl show subrouter -p MainPID --value)/exe)" = "$(sha256sum < /root/old)" ]'
SINCE=$(sh_box 'date +%s')
serves_file() { sh_box 'cd /root && env -i HOME=/root PATH="$PATH" /usr/local/bin/subrouter config | grep -E "^public_listen +0.0.0.0:31416 +config.json"'; }
no_alarm() { ! sh_box "journalctl -u subrouter --since @$SINCE --no-pager -o cat | grep -E 'is not opened|address already in use'"; }
check "the new worker goes by the file" until_true 20 'cd /root && env -i HOME=/root PATH="$PATH" /usr/local/bin/subrouter config | grep -E "^public_listen +0.0.0.0:31416 +config.json"'
check "with no false alarm" no_alarm
sh_box 'systemctl restart subrouter'
check "the box comes up on the file" until_true 90 'curl -fs -m 2 http://127.0.0.1:31415/_subrouter/health && curl -fsk -m 2 https://127.0.0.1:31416/_subrouter/health'
check "and goes by it" serves_file
check "with no false alarm either" no_alarm
deploy old > "$T/deploy.log" 2>&1; RC=$?
check "the old build goes back with its binary alone" said "DEPLOY OK"
check "and serves" runs old
deploy new > "$T/deploy.log" 2>&1; RC=$?
check "forth again" said "DEPLOY OK"
check "by the file" serves_file

sh_box 'mkdir -p /root/away; mv /var/lib/subrouter/config.json /root/away/'
deploy new2 > "$T/deploy.log" 2>&1; RC=$?
check "without the file a deploy goes by its good copy" said "DEPLOY OK"
check "and the new worker too" until_true 20 'cd /root && env -i HOME=/root PATH="$PATH" /usr/local/bin/subrouter config | grep -E "^public_listen +0.0.0.0:31416"'
sh_box 'mv /var/lib/subrouter/config.last-good.json /root/away/'
deploy new > "$T/deploy.log" 2>&1; RC=$?
check "without both a deploy changes nothing" said "Nothing was changed"
check "and the build that runs goes on" runs new2
sh_box 'mv /root/away/config.* /var/lib/subrouter/'

echo "== 8. bootstrap.sh closes the public address, which the service's arguments open"
docker cp -q "$HERE/../lightsail/bootstrap.sh" "$NAME:/root/bootstrap.sh"
sh_box 'printf "#!/bin/sh\n[ \"\$1\" != ip ] || echo 127.0.0.1\n" > /usr/local/bin/tailscale; chmod 755 /usr/local/bin/tailscale'
bootstrap() { in_box env SUBROUTER_PUBLIC_PORT="$1" bash /root/bootstrap.sh /root/new > "$T/deploy.log" 2>&1; RC=$?; }
answers() { sh_box "curl -sk -o /dev/null -m 5 https://127.0.0.1:$1/_subrouter/health"; }
check "it is open" answers 31416
bootstrap off
check "SUBROUTER_PUBLIC_PORT=off ends well" rc 0
check "and nobody answers there any more" sh_box '! curl -sk -o /dev/null -m 5 https://127.0.0.1:31416/_subrouter/health'
bootstrap 31416
check "SUBROUTER_PUBLIC_PORT=31416 opens it again" rc 0
check "and it answers" answers 31416

# bootstrap.sh has written the unit anew. A new box has nothing beside it. The reboot of 5d took the made-up provider and the clients'
# token along.
sh_box 'rm /etc/systemd/system/subrouter.service.d/50-supervised.conf; systemctl daemon-reload; systemctl restart subrouter
  systemctl reset-failed provider 2>/dev/null; systemd-run -q --unit=provider python3 /root/box.py upstream
  sudo -u subrouter /usr/local/bin/subrouter token mint clients-again --role peer --sessions /var/lib/subrouter/sessions.json | grep -o "srk_[^ ]*" > /tmp/turns-token; [ -s /tmp/turns-token ]' ||
  { echo "no provider or no token for step 9"; FAILS=$((FAILS + 1)); }
check "the unit alone runs the supervisor" shaped supervised
step "9a. another build on a box whose unit runs the supervisor by itself" deploy new2
check "the deploy says OK" said "DEPLOY OK"
check "by a reload" said "== 4. reload =="
check "the build serves" runs new2
check "nobody waited over $WAIT_MAX ms or was turned away" under 0
finish_streams
check "each streaming turn ended whole" held stream 'r.get("complete") and r["parts"] > 5'
BEGAN=$SECONDS
step "9b. a restart of it" deploy new RESTART_SUPERVISOR=1 DRAIN_GRACE_SECONDS=30
TOOK=$((SECONDS - BEGAN)); echo "  it took ${TOOK}s"
check "the deploy says OK" said "DEPLOY OK"
check "the build serves" runs new
check "the supervisor itself is that build" sh_box '[ "$(sha256sum < /proc/$(systemctl show subrouter -p MainPID --value)/exe)" = "$(sha256sum < /root/new)" ]'
check "it ended soon after its 30 s, and not with the unit's 10 minutes" [ "$TOOK" -lt 180 ]
finish_streams

[ "$FAILS" = 0 ] && echo "REHEARSAL PASSED" || echo "REHEARSAL FAILED: $FAILS check(s)"
[ "$FAILS" = 0 ]

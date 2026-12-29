#!/usr/bin/env bash
# new-linux.sh <linux build> [<build of upstream's>]: clean Ubuntu containers with a systemd of their own and no network. One is a
# person's own machine (sr setup), one a server for others (install-systemd), each set up as the guides say, up to an answered turn of a
# made-up provider. With upstream's program there are two more, which it has set up, and where this build takes its place and leaves it.
# big.yml plays it each night. It needs Docker, and touches nothing of the machine that it runs on but two containers and an image.
set -uo pipefail
NEW=$1 OLD=${2:-} TREE=$(cd "$(dirname "$0")/../.." && pwd) IMAGE=subrouter-new-install SAID=$(mktemp -d)
trap 'rm -rf "$SAID"' EXIT
docker build -q -t "$IMAGE" - >/dev/null <<'D' || exit 2
FROM ubuntu:24.04
RUN apt-get update -q && DEBIAN_FRONTEND=noninteractive apt-get install -yq --no-install-recommends \
  systemd systemd-sysv dbus dbus-user-session curl sudo python3 iproute2 procps >/dev/null && useradd -m -s /bin/bash person
CMD ["/sbin/init"]
D
check() { local what=$1; shift; if "$@" > "$SAID/$NAME" 2>&1; then echo "  PASS $what"; else echo "  FAIL $what"; sed 's/^/       /' "$SAID/$NAME" | tail -30; FAILS=$((FAILS + 1)); fi; }
machine() { # name
  NAME=$1 FAILS=0; trap 'docker rm -f "$NAME" >/dev/null 2>&1' EXIT
  docker run -d --name "$NAME" --network none --privileged --cgroupns=private --tmpfs /run --tmpfs /run/lock "$IMAGE" >/dev/null || exit 2
  for _ in $(seq 60); do docker exec "$NAME" systemctl is-system-running 2>/dev/null | grep -qE 'running|degraded' && break; sleep 1; done
  docker cp -q "$NEW" "$NAME:/tmp/subrouter"; [ -z "$OLD" ] || docker cp -q "$OLD" "$NAME:/tmp/upstream"; docker cp -q "$TREE/ops/deploy/tests/box_rehearsal.py" "$NAME:/tmp/box.py"
  docker exec "$NAME" bash -c 'chmod 755 /tmp/subrouter /tmp/upstream /tmp/box.py 2>/dev/null; systemd-run -q --unit=provider python3 /tmp/box.py upstream'
}
root() { docker exec -i "$NAME" bash -c "$1"; }
person() { docker exec -i -u person "$NAME" bash -c "export XDG_RUNTIME_DIR=/run/user/\$(id -u) PATH=\$HOME/.local/bin:/usr/bin:/bin; cd ~; $1"; }
TURN='curl -s -m 60 -w "\n%{http_code}" -H "Content-Type: application/json" -H "X-Subrouter-Agent: codex" -H "X-Subrouter-Session: s1" -d "{\"model\":\"gpt-test\",\"stream\":true,\"input\":\"turn-quick\"}"'
answered() { "$@" | tee /dev/stderr | grep -c 'response.completed\|^200$' | grep -qx '[2-9]'; }
refused() { "$@" | tail -1 | grep -qx 401; }

own() {
echo "== a person's own machine: sr setup"
machine new-own-$$
root 'loginctl enable-linger person; for _ in $(seq 30); do [ -S /run/user/$(id -u person)/bus ] && break; sleep 1; done'
# The one thing that no person does: the provider of this unit is the made-up one.
person 'mkdir -p ~/.config/systemd/user/subrouter.service.d && printf "[Service]\nExecStart=\nExecStart=%%h/.local/bin/subrouter serve --cloud-config %%h/.config/subrouter/cloud.json --sr-switch-interval 0 --fetch-usage=false --codex-upstream http://127.0.0.1:9000/backend-api/codex\n" > ~/.config/systemd/user/subrouter.service.d/provider.conf
  mkdir -p ~/.subrouter && chmod 700 ~/.subrouter && python3 /tmp/box.py account ~/.subrouter/codex/accounts'
check "there is no config.json before" person '[ ! -e ~/.subrouter/config.json ]'
check "sr setup" person '/tmp/subrouter setup --storage local --no-config --yes'
check "the daemon answers" person 'for _ in $(seq 60); do curl -fs -m 2 http://127.0.0.1:31415/_subrouter/health && exit 0; sleep 1; done; journalctl --user -u subrouter -n 30 --no-pager; exit 1'
check "setup made no token and no file of settings" person '[ ! -e ~/.subrouter/config.json ] && [ ! -e ~/.config/subrouter/cloud.json ]'
check "a turn is answered, without a token" answered person "$TURN http://127.0.0.1:31415/v1/responses"
check "sr config says that there is none" person 'sr config | tee /dev/stderr | grep -E "^token +- +default"'
check "a second sr setup leaves the service as it is" person 'unit=~/.config/systemd/user/subrouter.service; a=$(sha256sum $unit); sr setup --storage local --no-config --yes && [ "$a" = "$(sha256sum $unit)" ]'
[ "$FAILS" = 0 ]
}

server() {
echo "== a server for other machines: install-systemd"
machine new-server-$$
root 'ip addr add 100.64.0.9/32 dev lo; ip addr add 100.64.0.10/32 dev lo; cp /tmp/subrouter /root/sr'
check "install-systemd refuses an address that others reach, without a token" root '! /root/sr install-systemd --addr 100.64.0.9:31415 --start=false && /root/sr install-systemd --addr 100.64.0.9:31415 --start=false 2>&1 | grep "token mint"'
check "install-systemd" root '/root/sr install-systemd --extra-args "--codex-upstream http://127.0.0.1:9000/backend-api/codex --fetch-usage=false"'
check "it answers on this machine" root 'for _ in $(seq 60); do curl -fs -m 2 http://127.0.0.1:31415/_subrouter/health && exit 0; sleep 1; done; journalctl -u subrouter -n 30 --no-pager; exit 1'
check "an account" root 'python3 /tmp/box.py account /var/lib/subrouter/codex/accounts && chown -R subrouter:subrouter /var/lib/subrouter/codex && chmod 600 /var/lib/subrouter/codex/accounts/*.json'
check "an administrator's token" root 'cd /root && subrouter token mint me --role admin --sessions /var/lib/subrouter/sessions.json | grep -o "srk_[^ ]*" > /root/admin'
check "a token for turns" root 'cd /root && subrouter token mint laptop --role peer --sessions /var/lib/subrouter/sessions.json | grep -o "srk_[^ ]*" > /root/turns'
check "a public address" root 'cd /root && sr config set public_listen 0.0.0.0:31416'
check "the address that others reach" root '/root/sr install-systemd --addr 100.64.0.9:31415'
check "it answers there" root 'for _ in $(seq 60); do curl -fs -m 2 http://100.64.0.9:31415/_subrouter/health && curl -fsk -m 2 https://127.0.0.1:31416/_subrouter/health && exit 0; sleep 1; done; journalctl -u subrouter -n 30 --no-pager; exit 1'
check "config.json is the service's own" root '[ "$(stat -c "%U %a" /var/lib/subrouter/config.json)" = "subrouter 600" ] && cat /var/lib/subrouter/config.json && grep -q 100.64.0.9:31415 /var/lib/subrouter/config.json'
check "a turn from another machine is answered" answered root "$TURN --interface 100.64.0.10 -H \"Authorization: Bearer \$(cat /root/turns)\" http://100.64.0.9:31415/v1/responses"
check "and at the public address" answered root "$TURN -k -H \"Authorization: Bearer \$(cat /root/turns)\" https://127.0.0.1:31416/v1/responses"
check "without a token it is refused" refused root "$TURN --interface 100.64.0.10 http://100.64.0.9:31415/v1/responses"
check "and commands take the administrator's" root '[ "$(curl -s -o /dev/null -w "%{http_code}" --interface 100.64.0.10 -H "Authorization: Bearer $(cat /root/admin)" http://100.64.0.9:31415/_subrouter/accounts)$(curl -s -o /dev/null -w "%{http_code}" --interface 100.64.0.10 -H "Authorization: Bearer $(cat /root/turns)" http://100.64.0.9:31415/_subrouter/accounts)" = 200401 ]'
check "nothing stands beside the file" root '! journalctl -u subrouter --no-pager -o cat | grep "do not count"'
check "install-systemd again changes nothing" root 'a=$(cat /var/lib/subrouter/config.json /etc/systemd/system/subrouter.*); /root/sr install-systemd --start=false && [ "$a" = "$(cat /var/lib/subrouter/config.json /etc/systemd/system/subrouter.*)" ]'
# A second Subrouter beside the first: a name, an address and a folder of its own, and nothing of the first changes.
FIRST='{ cat /etc/default/subrouter /etc/systemd/system/subrouter.* /var/lib/subrouter/config.json; systemctl show -p MainPID subrouter; }'
HEALTH='for _ in $(seq 60); do curl -fs -m 2 http://127.0.0.1:31500/_subrouter/health && exit 0; sleep 1; done; journalctl -u second -n 30 --no-pager; exit 1'
root "$FIRST > /root/first"
check "a second service gets no address that the first has" root '! /root/sr install-systemd --service second --addr 100.64.0.9:31415 && [ ! -e /var/lib/second ]'
check "install-systemd --service" root '/root/sr install-systemd --service second --addr 127.0.0.1:31500 --user router --group staff --install-path /opt/second/subrouter --extra-args "--codex-upstream http://127.0.0.1:9000/backend-api/codex --fetch-usage=false"'
check "the second answers" root "$HEALTH"
check "it has an account of its own" root 'python3 /tmp/box.py account /var/lib/second/codex/accounts && chown -R router:staff /var/lib/second/codex && chmod 600 /var/lib/second/codex/accounts/*.json'
check "its files belong to its user and group" root '[ "$(stat -c "%U:%G" /var/lib/second /var/lib/second/config.json | sort -u)" = router:staff ] && [ "$(ps -o user=,group= -p "$(systemctl show -P MainPID second)" | xargs)" = "router staff" ]'
check "sr reaches the one that is named" root 'SUBROUTER_STATE_DIR=/var/lib/second sr daemon restart && SUBROUTER_STATE_DIR=/var/lib/second sr daemon | grep 31500'
check "and answers a turn" answered root "$TURN http://127.0.0.1:31500/v1/responses"
check "installed again by its name alone it stays as it is" root 'a=$(cat /var/lib/second/config.json /etc/default/second /etc/systemd/system/second.*); /root/sr install-systemd --service second && [ "$a" = "$(cat /var/lib/second/config.json /etc/default/second /etc/systemd/system/second.*)" ]'
check "the first was not touched" root "[ \"\$($FIRST)\" = \"\$(cat /root/first)\" ]"
docker restart "$NAME" >/dev/null; sleep 3; root 'ip addr add 100.64.0.9/32 dev lo; ip addr add 100.64.0.10/32 dev lo'
check "it comes back after a reboot" root 'for _ in $(seq 90); do curl -fs -m 2 http://100.64.0.9:31415/_subrouter/health && exit 0; sleep 1; done; journalctl -u subrouter -b -n 30 --no-pager; exit 1'
check "and so does the second" root "$HEALTH"
root "$FIRST > /root/first"
check "sr cleanup takes the second away by its name" root 'sr cleanup | grep "cleanup --service second" && sr cleanup --service second --purge --yes && [ -z "$(ls -d /etc/systemd/system/second.* /etc/default/second /var/lib/second 2>/dev/null)" ] && ! curl -fs -m 2 http://127.0.0.1:31500/_subrouter/health'
check "and the first goes on" root "[ \"\$($FIRST)\" = \"\$(cat /root/first)\" ] && curl -fs -m 2 http://100.64.0.9:31415/_subrouter/health"
[ "$FAILS" = 0 ]
}

UP='for _ in $(seq 60); do curl -fs -m 2 http://127.0.0.1:31415/_subrouter/health && exit 0; sleep 1; done; journalctl -u subrouter -n 30 --no-pager; exit 1'
# What the clients of a server have to find under either program: name, the word before a turn from elsewhere without a token.
serves() { # words, whoever asks from another machine with nothing to show
  check "$1: it answers" root "$UP"
  check "$1: a turn on the machine itself" answered root "$TURN http://127.0.0.1:31415/v1/responses"
  check "$1: a turn from another machine with nothing to show is $2" "$2" root "$TURN --interface 100.64.0.10 http://100.64.0.9:31415/v1/responses"
  check "$1: the administrator's token opens the commands from there" root '[ "$(curl -s -o /dev/null -w "%{http_code}" --interface 100.64.0.10 -H "Authorization: Bearer $(cat /root/admin)" http://100.64.0.9:31415/_subrouter/accounts)$(curl -s -o /dev/null -w "%{http_code}" --interface 100.64.0.10 http://100.64.0.9:31415/_subrouter/accounts)" = 200401 ]'
  check "$1: the environment file is as upstream left the tokens" root 'grep SUBROUTER_ADMIN_TOKEN /etc/default/subrouter | grep -q "$(cat /root/admin)"'
}
BEGUN='journalctl -u subrouter --no-pager -o cat | grep "config.json is begun" | tee /dev/stderr | grep "shared-admin from SUBROUTER_ADMIN_TOKEN" | grep -q "token mint <name> --role membership" && [ "$(stat -c "%U %a" /var/lib/subrouter/config.json /var/lib/subrouter/access-tokens.json | sort -u)" = "subrouter 600" ]'

upstreams_server() {
echo "== a server that upstream's program set up"
machine new-from-server-$$
root 'ip addr add 100.64.0.9/32 dev lo; ip addr add 100.64.0.10/32 dev lo; cp /tmp/subrouter /root/sr; head -c 20 /dev/urandom | od -An -tx1 | tr -d " \n" > /root/admin'
check "upstream's install-systemd, as its README has it" root '/tmp/upstream install-systemd --addr 0.0.0.0:31415 --admin-token "$(cat /root/admin)" --extra-args "--codex-upstream http://127.0.0.1:9000/backend-api/codex --fetch-usage=false" && python3 /tmp/box.py account /var/lib/subrouter/codex/accounts && chown -R subrouter:subrouter /var/lib/subrouter/codex && chmod 600 /var/lib/subrouter/codex/accounts/*.json && systemctl restart subrouter'
serves "upstream's program" answered
root 'sha256sum /etc/default/subrouter /etc/systemd/system/subrouter.* > /root/before'
root 'cp /tmp/subrouter /usr/local/bin/subrouter.new && mv /usr/local/bin/subrouter.new /usr/local/bin/subrouter && systemctl restart subrouter'
serves "this one in the place of the file" refused
check "its log says what it took and what is to do, and the files are the service's own" root "$BEGUN"
check "sr status names it, and the files of the service are as they were" root 'sudo -H -u subrouter env SUBROUTER_STATE_DIR=/var/lib/subrouter sr status | tee /dev/stderr | grep -q "From before config.json, --addr" && sha256sum -c --quiet /root/before'
check "a token that is minted opens turns from there at once" answered root "subrouter token mint laptop --role membership --sessions /var/lib/subrouter/sessions.json 2>/dev/null > /root/turns; $TURN --interface 100.64.0.10 -H \"Authorization: Bearer \$(cat /root/turns)\" http://100.64.0.9:31415/v1/responses"
check "and sr status is quiet then" root '! sudo -H -u subrouter env SUBROUTER_STATE_DIR=/var/lib/subrouter sr status | grep "From before"'
root 'cp /tmp/upstream /usr/local/bin/subrouter.new && mv /usr/local/bin/subrouter.new /usr/local/bin/subrouter && systemctl restart subrouter'
serves "upstream's program put back" answered
root 'rm /var/lib/subrouter/config.json /var/lib/subrouter/config.last-good.json /var/lib/subrouter/config.begun.json /var/lib/subrouter/access-tokens.json'
check "sr config as another user begins no file that would keep the daemon from its settings" root '! sudo -H -u subrouter env SUBROUTER_STATE_DIR=/var/lib/subrouter /root/sr config set log_level debug 2>&1 | tee /dev/stderr | grep "Changed" && [ ! -e /var/lib/subrouter/config.json ]'
check "install-systemd over it" root '/root/sr install-systemd 2>&1 | tee /dev/stderr | grep "shared-admin from SUBROUTER_ADMIN_TOKEN"'
serves "this one by its installer" refused
check "with a supervisor, and its files the service's own" root 'systemctl cat subrouter | grep -q "subrouter supervise" && [ "$(stat -c "%U %a" /var/lib/subrouter/*.json | sort -u)" = "subrouter 600" ]'
check "upstream's install-systemd again" root '/tmp/upstream install-systemd'
serves "upstream's program by its installer" answered
[ "$FAILS" = 0 ]
}

upstreams_person() {
echo "== a person's machine that upstream's program set up"
machine new-from-own-$$
root 'loginctl enable-linger person; for _ in $(seq 30); do [ -S /run/user/$(id -u person)/bus ] && break; sleep 1; done'
OWNUP='for _ in $(seq 60); do curl -fs -m 2 http://127.0.0.1:31415/_subrouter/health && exit 0; sleep 1; done; journalctl --user -u subrouter -n 30 --no-pager; exit 1'
person 'mkdir -p ~/.config/subrouter ~/.config/systemd/user/subrouter.service.d && printf "[Service]\nEnvironment=NO_PROXY=127.0.0.1\n" > ~/.config/systemd/user/subrouter.service.d/provider.conf'
check "upstream's sr storage local and sr setup" person '/tmp/upstream storage local && python3 /tmp/box.py account ~/.subrouter/codex/accounts && /tmp/upstream setup --yes'
person 'sed -i "s|--sr-switch-interval 0|--sr-switch-interval 0 --fetch-usage=false --codex-upstream http://127.0.0.1:9000/backend-api/codex|" ~/.config/systemd/user/subrouter.service && systemctl --user daemon-reload && systemctl --user restart subrouter'
OWN='KEY=$(python3 -c "import json,os;print(json.load(open(os.path.expanduser(\"~/.config/subrouter/cloud.json\")))[\"localProxyToken\"])")'
turns() {
  check "$1: it answers" person "$OWNUP"
  check "$1: a turn with the token that upstream's sr gives Codex and Claude Code" answered person "$OWN; $TURN -H \"Authorization: Bearer \$KEY\" http://127.0.0.1:31415/v1/responses"
  check "$1: and none without it" refused person "$TURN http://127.0.0.1:31415/v1/responses"
}
turns "upstream's program"
person 'cp /tmp/subrouter ~/.local/bin/new && mv ~/.local/bin/new ~/.local/bin/subrouter && systemctl --user restart subrouter'
turns "this one in the place of the file"
check "sr status has nothing to say of the settings" person '! sr status | grep "Settings of this machine"'
person 'cp /tmp/upstream ~/.local/bin/new && mv ~/.local/bin/new ~/.local/bin/subrouter && systemctl --user restart subrouter'
turns "upstream's program put back"
person 'rm ~/.subrouter/config*.json ~/.subrouter/access-tokens.json'
check "sr setup over it" person '/tmp/subrouter setup --no-config --yes'
turns "this one by sr setup"
check "sr doctor" person 'sr doctor | tee /dev/stderr | grep "token from cloud.json"'
[ "$FAILS" = 0 ]
}

# All at once, since none knows of another.
ALL="own server"; [ -z "$OLD" ] || ALL="$ALL upstreams_server upstreams_person"
for one in $ALL; do ($one) > "$SAID/$one" & RUNS="${RUNS:-} $!"; done
FAILED=0; for run in $RUNS; do wait "$run" || FAILED=1; done
for one in $ALL; do cat "$SAID/$one"; done
[ "$FAILED" = 0 ] && echo "NEW INSTALL PASSED" || { echo "NEW INSTALL FAILED"; exit 1; }

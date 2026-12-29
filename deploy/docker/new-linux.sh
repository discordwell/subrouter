#!/usr/bin/env bash
# new-linux.sh <linux build>: two clean Ubuntu containers with a systemd of their own and no network. One is a person's own machine
# (sr setup), one a server for others (install-systemd), each set up as the guides say, up to an answered turn of a made-up provider.
# big.yml plays it each night. It needs Docker, and touches nothing of the machine that it runs on but two containers and an image.
set -uo pipefail
NEW=$1 TREE=$(cd "$(dirname "$0")/../.." && pwd) IMAGE=subrouter-new-install SAID=$(mktemp -d)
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
  docker cp -q "$NEW" "$NAME:/tmp/subrouter"; docker cp -q "$TREE/ops/deploy/tests/box_rehearsal.py" "$NAME:/tmp/box.py"
  docker exec "$NAME" bash -c 'chmod 755 /tmp/subrouter /tmp/box.py; systemd-run -q --unit=provider python3 /tmp/box.py upstream'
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

# Both at once, since neither knows of the other.
(own) > "$SAID/own" & (server) > "$SAID/server" & wait %1; ONE=$?; wait %2; TWO=$?
cat "$SAID/own" "$SAID/server"
[ "$ONE$TWO" = 00 ] && echo "NEW INSTALL PASSED" || { echo "NEW INSTALL FAILED"; exit 1; }

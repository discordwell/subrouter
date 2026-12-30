#!/usr/bin/env bash
# attach-host.sh <linux build>: sr host between two clean Ubuntu containers, each with a systemd and an sshd of its own, on a network that
# leads nowhere else. One is a person's machine with a pool, whose provider is made up, the other one a host that they reach by ssh. One
# such pair goes through a tunnel: a line that is cut or goes silent, a new token under running turns, a restart of either machine, and
# nothing left after detach. The host of the other pair reaches the pool itself. big.yml plays it each night, after new-linux.sh. It needs
# Docker, and touches nothing of the machine that it runs on but its containers, their networks and an image.
set -uo pipefail
NEW=$1 TREE=$(cd "$(dirname "$0")/../.." && pwd) IMAGE=subrouter-attach-host SAID=$(mktemp -d)
trap 'rm -rf "$SAID"' EXIT
docker build -q -t "$IMAGE" - >/dev/null <<'D' || exit 2
FROM ubuntu:24.04
RUN apt-get update -q && DEBIAN_FRONTEND=noninteractive apt-get install -yq --no-install-recommends systemd systemd-sysv dbus \
  dbus-user-session libpam-systemd polkitd curl python3 iproute2 iptables procps openssh-server openssh-client >/dev/null && useradd -m -s /bin/bash person
CMD ["/sbin/init"]
D
check() { local what=$1; shift; if "$@" > "$SAID/$NET" 2>&1; then echo "  PASS $what"; else echo "  FAIL $what"; sed 's/^/       /' "$SAID/$NET" | tail -30; FAILS=$((FAILS + 1)); fi; }
root() { docker exec -i -w /root "$1" bash -c "$2"; }
person() { docker exec -i -u person "$1" bash -c "export USER=person XDG_RUNTIME_DIR=/run/user/\$(id -u) PATH=\$HOME/.local/bin:/usr/bin:/bin; cd ~; $2"; }
boot() { for _ in $(seq 120); do docker exec "$1" systemctl is-system-running 2>/dev/null | grep -qE 'running|degraded' && return; sleep 0.5; done; }
UP='for _ in $(seq 90); do curl -fs -m 5 http://127.0.0.1:31415/_subrouter/health | grep -q "\"ok\": *true" && exit 0; sleep 1; done; curl -s http://127.0.0.1:31415/_subrouter/health; exit 1'
ATTACH='sr host attach far --version /opt/subrouter'
turn() { echo "curl -s -m 100 -H 'Content-Type: application/json' -H 'X-Subrouter-Agent: codex' -H 'X-Subrouter-Session: $1' -d '{\"model\":\"gpt-test\",\"stream\":true,\"input\":\"$2\"}' http://127.0.0.1:31415/v1/responses"; }
QUICK="$(turn quick turn-quick) | grep -q response.completed"
NONE='[ -z "$(ls -d ~/.local/share/subrouter-host ~/.local/bin/* ~/.config/systemd/user/*host* /tmp/tmp.* 2>/dev/null)" ] && ! pgrep -x subrouter && ! systemctl --user list-units --all | grep subrouter-host && ! curl -s -m 5 http://127.0.0.1:31415/'
HERE='[ ! -e ~/.subrouter/hosts.json ] && ! systemctl --user list-units --all | grep subrouter-host && ! ls ~/.config/systemd/user | grep host && ! subrouter token list | grep "^host-.* active"'
pair() { # way: a pool and a host of its own
  NET=attach-$1-$$ POOL=pool-$1-$$ HOST=host-$1-$$ FAILS=0; trap 'docker rm -f "$POOL" "$HOST" >/dev/null 2>&1; docker network rm "$NET" >/dev/null 2>&1' EXIT
  docker network create --internal "$NET" >/dev/null || exit 2
  for one in "$POOL" "$HOST"; do docker run -d --name "$one" --hostname "${one%-*}" --network "$NET" --privileged --cgroupns=private --tmpfs /run --tmpfs /run/lock "$IMAGE" >/dev/null || exit 2; done
  boot "$POOL"; boot "$HOST"
  docker cp -q "$NEW" "$POOL:/opt/subrouter"; docker cp -q "$TREE/ops/deploy/tests/box_rehearsal.py" "$POOL:/opt/box.py"
  root "$POOL" 'chmod 755 /opt/subrouter /opt/box.py; printf "[Service]\nExecStart=/usr/bin/python3 /opt/box.py upstream\n[Install]\nWantedBy=multi-user.target\n" > /etc/systemd/system/provider.service
    systemctl enable -q --now provider; loginctl enable-linger person; for _ in $(seq 60); do [ -S /run/user/$(id -u person)/bus ] && break; sleep 0.5; done'
  person "$POOL" "mkdir -m 700 ~/.ssh ~/.subrouter; ssh-keygen -q -t ed25519 -N '' -f ~/.ssh/id_ed25519; printf 'Host far\n  HostName $HOST\n  HostKeyAlias far\n' > ~/.ssh/config; python3 /opt/box.py account ~/.subrouter/codex/accounts"
  person "$POOL" 'cat ~/.ssh/id_ed25519.pub' | person "$HOST" 'mkdir -m 700 ~/.ssh; cat > ~/.ssh/authorized_keys'
  # The one thing that no person does: the provider of this unit is the made-up one.
  person "$POOL" '/opt/subrouter setup --storage local --no-config --yes >/dev/null 2>&1; mkdir ~/.config/systemd/user/subrouter.service.d
    { printf "[Service]\nExecStart=\n"; sed -n "s|^ExecStart=.*|& --fetch-usage=false --codex-upstream http://127.0.0.1:9000/backend-api/codex|p" ~/.config/systemd/user/subrouter.service; } > ~/.config/systemd/user/subrouter.service.d/provider.conf
    systemctl --user daemon-reload; systemctl --user restart subrouter'
  check "the pool answers" person "$POOL" "$UP"
}

tunnel() {
echo "== by a tunnel"
pair tunnel
check "a host whose key nobody has taken yet is named so" person "$POOL" "$ATTACH 2>&1 | grep 'does not know the key of far yet'"
person "$POOL" 'ssh -o StrictHostKeyChecking=accept-new far true 2>/dev/null'
person "$POOL" 'mkdir /tmp/cut; cat > /tmp/cut/ssh; chmod 755 /tmp/cut/ssh' <<'E' # is killed with half the program on its way, and the next time when it brings the token
#!/bin/sh
case "$*" in *"wc -c"*) [ -e /tmp/cut/once ] || { : > /tmp/cut/once; { head -c 3000000; sleep 2; } | /usr/bin/ssh "$@" & sleep 1; kill -9 $!; exit 255; };;
*token.new*) /usr/bin/ssh "$@" & sleep 0.4; kill -9 $!; exit 255;; esac; exec /usr/bin/ssh "$@"
E
check "attach is cut in the middle, twice" person "$POOL" "PATH=/tmp/cut:\$PATH; ! $ATTACH && ! $ATTACH"
check "the same command goes on" person "$POOL" "$ATTACH | tee /dev/stderr | grep 'far now uses this machine through a tunnel'"
check "a turn on the host is answered" person "$HOST" "$QUICK"
check "status says that all is well" person "$POOL" 'sr host status | tee /dev/stderr | grep "pool:    ok" && sr host watch --once | grep "✓ tunnel"'
person "$HOST" "$(turn long 'turn-stream until:/tmp/stop') > /tmp/long; echo ended >> /tmp/long" & LONG=$!
person "$HOST" "while [ ! -e /tmp/enough ]; do $QUICK && echo yes || echo no; sleep 0.1; done > /tmp/turns" & TURNS=$!
person "$POOL" "python3 -c 'import json,os,re; p=os.path.expanduser(\"~/.subrouter/hosts.json\"); s=open(p).read(); open(p,\"w\").write(re.sub(r\"\\\"ends\\\": \\\"\\d+\", \"\\\"ends\\\": \\\"2001\", s))'"
check "a new token, while turns run" person "$POOL" "$ATTACH && [ \$(subrouter token list | grep -c '^host-.* active') = 1 ]"
sleep 2; root "$HOST" 'touch /tmp/enough'; wait $TURNS
check "another build, while a turn runs" person "$POOL" "{ cat /opt/subrouter; echo; } > /tmp/next; sr host attach far --version /tmp/next | tee /dev/stderr | grep Putting"
root "$POOL" 'touch /tmp/stop'; wait $LONG
check "and none of them is cut or refused" root "$HOST" 'tail -n 3 /tmp/turns /tmp/long; grep -q response.completed /tmp/long && ! grep -q no /tmp/turns && [ $(wc -l < /tmp/turns) -gt 5 ]'
# As when a laptop wakes up in another network: nobody ends the old connection, and the host's sshd keeps the port of the tunnel for it.
check "the line goes silent" root "$POOL" 'at=$(ss -tnpH state established "( dport = :22 )" | sed -nE "s/^[^ ]+ +[^ ]+ +[^ ]+:([0-9]+) .*\"ssh\".*/\1/p" | head -1); [ -n "$at" ] && iptables -A OUTPUT -p tcp --sport "$at" -j DROP && iptables -A INPUT -p tcp --dport "$at" -j DROP'
check "and within two minutes a turn is answered again" person "$HOST" "for _ in \$(seq 24); do [ \$SECONDS -lt 120 ] || break; $QUICK && exit 0; sleep 3; done; exit 1"
docker restart "$HOST" >/dev/null; boot "$HOST"
check "the host was started anew, and its relay is back by itself" person "$HOST" "$UP; $QUICK"
docker restart "$POOL" >/dev/null; boot "$POOL"
check "the pool was started anew, and so is the tunnel" person "$HOST" "$UP; $QUICK"
check "detach" person "$POOL" 'sr host detach far | tee /dev/stderr | grep "Detached far"'
check "nothing is left on the host" person "$HOST" "$NONE"
check "and nothing here, nor an open address" person "$POOL" "$HERE && ! grep public_listen ~/.subrouter/config.json"
[ "$FAILS" = 0 ]
}

direct() {
echo "== directly"
pair direct
person "$POOL" 'ssh -o StrictHostKeyChecking=accept-new far true 2>/dev/null'
ADDRESS=$(docker inspect "$POOL" -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}'):31416
person "$POOL" "subrouter token mint laptop --role peer >/dev/null 2>&1; sr config set public_listen $ADDRESS >/dev/null; sr daemon restart; for _ in \$(seq 30); do curl -fsk -m 2 https://$ADDRESS/_subrouter/health >/dev/null && break; sleep 1; done" > /dev/null 2>&1
check "attach" person "$POOL" "$ATTACH | tee /dev/stderr | grep 'far now uses this machine directly' && ! ls ~/.config/systemd/user | grep host"
check "a turn on the host is answered" person "$HOST" "$QUICK"
check "detach" person "$POOL" 'sr host detach far | tee /dev/stderr | grep "Detached far"'
check "nothing is left on the host" person "$HOST" "$NONE"
check "and nothing here but the person's own address" person "$POOL" "$HERE && grep public_listen ~/.subrouter/config.json"
[ "$FAILS" = 0 ]
}

(tunnel) > "$SAID/tunnel" & T=$!; (direct) > "$SAID/direct" & D=$!
wait $T; A=$?; wait $D; B=$?; cat "$SAID/tunnel" "$SAID/direct"; [ $A$B = 00 ]

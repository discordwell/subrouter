#!/usr/bin/env bash
# new-linux.sh <linux build> [<build of upstream's> [<folder with the files of release 0.2.0>]]: clean Ubuntu containers with a systemd of
# their own and no network. One is a person's own machine (sr setup), one a server for others (install-systemd), each set up as the
# guides say, up to an answered turn of a made-up provider. With upstream's program there are two more, which it has set up, and where
# this build takes its place and leaves it, and with the release two that it has set up as its own guides say.
# big.yml plays it each night. MACHINES="own server" plays those alone. It needs Docker, and touches nothing of the machine that it runs
# on but its containers and an image.
set -uo pipefail
NEW=$1 OLD=${2:-} RELEASE=${3:-} TREE=$(cd "$(dirname "$0")/../.." && pwd) IMAGE=subrouter-new-install SAID=$(mktemp -d)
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
  docker cp -q "$NEW" "$NAME:/tmp/subrouter"; [ -z "$OLD" ] || docker cp -q "$OLD" "$NAME:/tmp/upstream"
  docker cp -q "$TREE/ops/deploy/tests/box_rehearsal.py" "$NAME:/tmp/box.py"; docker cp -q "$TREE/ops/deploy/tests/ask.sh" "$NAME:/tmp/ask.sh"
  docker exec "$NAME" bash -c 'chmod 755 /tmp/subrouter /tmp/upstream /tmp/box.py 2>/dev/null; systemd-run -q --unit=provider python3 /tmp/box.py upstream'
}
root() { docker exec -i -w /root "$NAME" bash -c "$1"; }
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
person 'rm -f ~/.subrouter/config*.json ~/.subrouter/access-tokens.json'
check "sr setup over it" person '/tmp/subrouter setup --no-config --yes'
turns "this one by sr setup"
check "sr doctor" person 'sr doctor | tee /dev/stderr | grep "token from cloud.json"'
[ "$FAILS" = 0 ]
}

# Release 0.2.0 with its files as they were published, and this build as the next one. Both come from a web server on the machine by the
# line that a person types, each by the install.sh of its own.
released() {
  docker exec "$NAME" mkdir -p /srv/0.2.0 /srv/latest
  for file in subrouter_0.2.0_linux_amd64 install.sh SHA256SUMS; do docker cp -q "$RELEASE/$file" "$NAME:/srv/0.2.0/$file" || exit 2; done
  docker cp -q "$TREE/install.sh" "$NAME:/srv/latest/install.sh"
  root 'cd /srv/0.2.0 && sha256sum -c --quiet --ignore-missing SHA256SUMS && cp subrouter_0.2.0_linux_amd64 /srv/latest/ && cd /srv/latest && cp /tmp/subrouter subrouter_0.3.0_linux_amd64 && sha256sum subrouter_* > SHA256SUMS &&
    chmod -R a+rX /srv && systemd-run -q --unit=web python3 -m http.server 9001 -b 127.0.0.1 -d /srv; systemd-run -q --unit=names python3 /tmp/box.py names; echo nameserver 127.0.0.1 > /etc/resolv.conf
    ip addr add 100.64.0.9/32 dev lo; ip addr add 100.64.0.10/32 dev lo; for _ in $(seq 50); do curl -fs -o /dev/null http://127.0.0.1:9001/ && exit 0; sleep 0.2; done; exit 1' || exit 2
}
typed() { echo "curl -fsSL http://127.0.0.1:9001/$1/install.sh | SUBROUTER_VERSION=$2 SUBROUTER_DOWNLOAD_BASE=http://127.0.0.1:9001/$1 sh"; }
LOGINS='grep -rhoE "\"(refresh_token|refreshToken|access_token|accessToken)\": ?\"[^\"]*" $STORES | tr -d " " | sort'
settled() { # words, whose shell: what holds under every program
  check "$1: each chat keeps its account" "$2" '[ -s ~/chats.was ] && diff ~/chats.was <(bash /tmp/ask.sh chats ~/chats)'
  check "$1: no login is renewed" root "$STORED; diff /root/logins <($LOGINS) && ! grep -E '^(auth.openai.com|console.anthropic.com|platform.claude.com)\$' /tmp/names"
}

releases_server() {
echo "== a server that release 0.2.0 set up"
machine new-release-server-$$; released
STORED='STORES=/var/lib/subrouter/codex'
BOXUP='for _ in $(seq 60); do curl -fs -m 2 http://100.64.0.9:31415/_subrouter/health && exit 0; sleep 1; done; journalctl -u subrouter -n 30 --no-pager; exit 1'
root 'mkdir /root/tokens; for one in admin import proxy; do head -c 32 /dev/urandom | od -An -tx1 | tr -d " \n" > /root/tokens/$one; done'
check "its install.sh" root "$(typed 0.2.0 0.2.0)"
check "its install-systemd, with the three tokens that its guide for a box has" root 'printf "%s\n%s\n%s\n" "$(cat tokens/admin)" "$(cat tokens/import)" "$(cat tokens/proxy)" | sr install-systemd --addr 100.64.0.9:31415 --admin-token-stdin --account-import-token-stdin --proxy-token-stdin \
  --extra-args "--public-addr 0.0.0.0:31416 --codex-upstream http://127.0.0.1:9000/backend-api/codex --fetch-usage=false"'
root 'printf "SUBROUTER_PUBLIC_ADMIN=1\nSUBROUTER_AUTO_RESET=1\nSUBROUTER_RESERVED_ACCOUNTS=owner@example.com,worker@example.com=0.1\nSUBROUTER_PIN_ONLY_ACCOUNTS=test@example.com\nSUBROUTER_HOST_ID=team-east-1\nSUBROUTER_HOLD_DEADLINE=5m\n" >> /etc/default/subrouter
  echo "{\"limit\": 12, \"per_account\": {\"worker@example.com\": 30}, \"tune\": {\"on\": false}}" > /var/lib/subrouter/admission.json
  for one in worker second owner test; do python3 /tmp/box.py account /var/lib/subrouter/codex/accounts $one; done; chown -R subrouter:subrouter /var/lib/subrouter; chmod 600 /var/lib/subrouter/codex/accounts/*.json; systemctl restart subrouter
  sudo -u subrouter subrouter token mint laptop --role peer --expires 90d --sessions /var/lib/subrouter/sessions.json 2>/dev/null | grep -o "srk_[^ ]*" > /root/tokens/named
  for n in 1 2 3 4 5 6; do echo "c$n gpt-test http://100.64.0.9:31415 /root/tokens/proxy"; done > /root/chats; echo "pinned gpt-test http://100.64.0.9:31415 /root/tokens/proxy X-Subrouter-Account-ID:test@example.com" >> /root/chats
  echo "public gpt-test https://100.64.0.9:31416 /root/tokens/named" >> /root/chats'
check "release 0.2.0 answers" root "$BOXUP"
root "bash /tmp/ask.sh chats /root/chats > /root/chats.was; bash /tmp/ask.sh opens /root/tokens > /root/opens; $STORED; $LOGINS > /root/logins; cp /var/lib/subrouter/access-tokens.json /root/named.json; sort /etc/default/subrouter > /root/environment; sha256sum /etc/default/subrouter /etc/systemd/system/subrouter.* /var/lib/subrouter/admission.json > /root/before"
check "its chats are answered, and the pinned one by its account" root 'cat chats.was opens; ! grep -v " by-" chats.was && grep -x "pinned by-test" chats.was && grep -x "public proxy: turns usage-status" opens'
[ "$FAILS" = 0 ] || return 1 # nothing after this would say anything
goes() { # words
  check "$1: it answers" root "$BOXUP"
  settled "$1" root
  check "$1: each token opens what it did, at each address" root 'diff opens <(bash /tmp/ask.sh opens /root/tokens)'
}
TAKEN='grep -A3 "\"owner@example.com\"" /var/lib/subrouter/config.json | grep "\"keep\": 0.05" && python3 -c "
import json; c = json.load(open(\"/var/lib/subrouter/config.json\"))
assert c[\"accounts\"] == {\"owner@example.com\": {\"keep\": 0.05}, \"test@example.com\": {\"pinned_only\": True}, \"worker@example.com\": {\"keep\": 0.1, \"turns\": 30}}, c[\"accounts\"]
assert (c[\"turns_per_account\"], c[\"claim_resets\"], c[\"public_admin\"], c[\"listen\"], c[\"public_listen\"]) == (12, True, True, \"100.64.0.9:31415\", \"0.0.0.0:31416\"), c.keys()"'
SR='sudo -H -u subrouter env SUBROUTER_STATE_DIR=/var/lib/subrouter sr'
FRESH='systemctl stop subrouter 2>/dev/null; rm -f /var/lib/subrouter/config*.json; cp /root/named.json /var/lib/subrouter/access-tokens.json; chown subrouter:subrouter /var/lib/subrouter/access-tokens.json'
root 'cp /tmp/subrouter /usr/local/bin/subrouter.new && mv /usr/local/bin/subrouter.new /usr/local/bin/subrouter && systemctl restart subrouter'
goes "this build in the place of the file"
check "kept and pinned accounts, turns, resets and addresses are taken over" root "$TAKEN"
check "its log says so once, and has nothing left to do" root 'journalctl -u subrouter --no-pager -o cat | grep "config.json is begun" | tee /dev/stderr | grep -c "SUBROUTER_HOLD_DEADLINE (how long" | grep -qx 1 && ! journalctl -u subrouter --no-pager -o cat | grep "config.json is begun" | grep "to do"'
check "sr status has nothing to say of the settings" root "! $SR status | grep 'From before'"
check "a new chat goes to no account that is kept for pinned ones" root 'for n in $(seq 8); do echo "n$n gpt-test http://100.64.0.9:31415 /root/tokens/proxy"; done > /root/new; bash /tmp/ask.sh chats /root/new | tee /dev/stderr | grep -c "by-[^t]" | grep -qx 8'
check "the files of the service are as they were" root 'sha256sum -c --quiet /root/before'
root 'cp /srv/0.2.0/subrouter_0.2.0_linux_amd64 /usr/local/bin/subrouter.new && chmod 755 /usr/local/bin/subrouter.new && mv /usr/local/bin/subrouter.new /usr/local/bin/subrouter && systemctl restart subrouter'
goes "release 0.2.0 put back"
root "$FRESH; systemctl start subrouter"
check "this build by the line that a person types, which names the next one" root "$(typed latest 0.3.0) | tee /dev/stderr | grep -A1 'The daemon goes on in the build of before' | grep 'subrouter install-systemd'"
check "and that one" root 'subrouter install-systemd | tee /dev/stderr | grep "has these settings of before now" && ! subrouter install-systemd | grep "To do"'
goes "this build by its installer"
check "kept and pinned accounts, turns, resets and addresses are taken over again" root "$TAKEN"
check "what sr server install of a laptop on release 0.2.0 sends, here with another administrator's token" root 'cp tokens/admin old; head -c 32 /dev/urandom | od -An -tx1 | tr -d " \n" > tokens/admin; sed -i "s/$(cat old)/$(cat tokens/admin)/" environment
  printf "%s\n%s\n" "$(cat tokens/admin)" "$(cat tokens/import)" | sr install-systemd --admin-token-stdin --account-import-token-stdin && diff environment <(sort /etc/default/subrouter)'
goes "with that token"
check "and the one before it opens nothing" root 'mkdir -p gone && mv old gone/old && bash /tmp/ask.sh opens /root/gone | tee /dev/stderr | grep old: | grep -v ": nothing" | wc -l | grep -qx 0'
check "sr update to release 0.2.0 changes nothing, and says how to go back" root '! sr update /srv/0.2.0/subrouter_0.2.0_linux_amd64 > /root/said 2>&1; cat /root/said; [ "$(wc -l < /root/said)" = 1 ] && grep "and then sudo subrouter install-systemd" /root/said'
check "release 0.2.0 by the same line, and its installer" root "$(typed latest 0.2.0) && subrouter install-systemd && subrouter version | grep ' 0.2.0 '"
goes "release 0.2.0 by its installer"
check "with the settings that it had" root 'diff /root/environment <(sort /etc/default/subrouter) && journalctl -u subrouter --no-pager -o cat | tail -40 | grep "SUBROUTER_AUTO_RESET=1"'
[ "$FAILS" = 0 ]
}
releases_person() {
echo "== a person's machine that release 0.2.0 set up, and a box of theirs that it runs too"
machine new-release-own-$$; released
STORED='STORES="/home/person/.subrouter/codex /var/lib/box/codex"'
root 'loginctl enable-linger person; for _ in $(seq 30); do [ -S /run/user/$(id -u person)/bus ] && break; sleep 1; done'
OWNUP='for _ in $(seq 60); do curl -fs -m 2 http://127.0.0.1:31415/_subrouter/health && exit 0; sleep 1; done; journalctl --user -u subrouter -n 30 --no-pager; exit 1'
root 'sysctl -qw net.ipv6.conf.lo.disable_ipv6=0; ip addr add fd7a:115c:a1e0::9/128 dev lo' # by which a program knows that its machine is on Tailscale
# The box, a daemon of its own with a login that the person's machine does not have, at a public address and by the one token for turns.
box() { # program
  root 'systemctl stop thebox 2>/dev/null; id box >/dev/null 2>&1 || useradd -m box; mkdir -p /var/lib/box /home/person/given; for one in boxadmin boxproxy; do [ -s given/$one ] || { mkdir -p given; head -c 32 /dev/urandom | od -An -tx1 | tr -d " \n" > given/$one; }; done
    cp given/* /home/person/given/; chown -R person /home/person/given; chown -R box /var/lib/box; cp '"$1"' /opt/box; chmod 755 /opt/box
    systemd-run -q --unit=thebox --uid=box -E SUBROUTER_STATE_DIR=/var/lib/box -E HOME=/home/box -E SUBROUTER_ADMIN_TOKEN=$(cat given/boxadmin) -E SUBROUTER_PROXY_TOKEN=$(cat given/boxproxy) /opt/box serve \
      --addr 100.64.0.9:32415 --public-addr 0.0.0.0:31416 --sessions /var/lib/box/sessions.json --fetch-usage=false --claude-upstream http://127.0.0.1:9000 --codex-upstream http://127.0.0.1:9000/backend-api/codex
    for _ in $(seq 50); do curl -fsk -m 2 -o /dev/null https://100.64.0.9:31416/_subrouter/health && exit 0; sleep 0.2; done; exit 1'
}
box /srv/0.2.0/subrouter_0.2.0_linux_amd64
check "the box has a login of its own" root 'curl -fs -H "Authorization: Bearer $(cat given/boxadmin)" -H "Content-Type: application/json" -d "{\"provider\":\"claude\",\"claude\":{\"name\":\"far\",\"credential\":{\"accessToken\":\"sk-ant-oat01-far\",\"refreshToken\":\"sk-ant-ort01-far\",\"subscriptionType\":\"max\",\"rateLimitTier\":\"default_claude_max_20x\",\"scopes\":[\"user:inference\",\"user:profile\"],\"expiresAt\":$(( ($(date +%s) + 1728000) * 1000 ))}}}" http://100.64.0.9:32415/_subrouter/account-import
  /opt/box fingerprint --sessions /var/lib/box/sessions.json | grep -oE "[0-9a-f]{64}" | head -1 > /home/person/given/pin; [ -s /home/person/given/pin ]'
check "release 0.2.0 by its install.sh" person "$(typed 0.2.0 0.2.0)"
check "its sr setup, once there is an account" person 'for one in worker second owner; do python3 /tmp/box.py account ~/.subrouter/codex/accounts $one; done; ~/bin/sr setup --yes'
# Only a rehearsal starts it so often in a minute (reset-failed), and has the third line and the words for serve. The rest is what its guides have a person set.
person 'mkdir -p ~/.config/systemd/user/subrouter.service.d; printf "[Service]\nEnvironment=SUBROUTER_ALLOW_LOOPBACK_PROXY=1 SUBROUTER_AUTO_RESET=1 SUBROUTER_REMOTE_POOLS_FILE=%%h/.subrouter/peers.json SUBROUTER_PEER_TAILNET=box=100.64.0.9\nEnvironment=\"SUBROUTER_RESERVED_ACCOUNTS=owner@example.com=0.2\"\nEnvironment=NO_PROXY=127.0.0.1\n" > ~/.config/systemd/user/subrouter.service.d/override.conf
  sed -i "s|--sr-switch-interval 0|--sr-switch-interval 0 --fetch-usage=false --codex-upstream http://127.0.0.1:9000/backend-api/codex|" ~/.config/systemd/user/subrouter.service
  echo "{\"limit\": 10, \"tune\": {\"max\": 20}}" > ~/.subrouter/admission.json; (umask 077; head -c 32 /dev/urandom | base64 > ~/.subrouter/codex/remote.key
  echo "{\"peers\": [{\"name\": \"box\", \"url\": \"https://100.64.0.9:31416\", \"token\": \"$(cat ~/given/boxproxy)\", \"fingerprint\": \"$(cat ~/given/pin)\"}]}" > ~/.subrouter/peers.json)
  systemctl --user daemon-reload; systemctl --user reset-failed; systemctl --user restart subrouter
  for n in 1 2 3 4 5; do echo "c$n gpt-test http://127.0.0.1:31415 -"; done > ~/chats; echo "far1 claude-opus-5-6 http://127.0.0.1:31415 -
far2 claude-opus-5-6 http://127.0.0.1:31415 /home/person/key" >> ~/chats; python3 -c "import json; print(json.load(open(\"/home/person/.config/subrouter/cloud.json\"))[\"localProxyToken\"])" > ~/key'
check "its sr knows the box for commands too" person '~/bin/sr server add box --url http://100.64.0.9:32415 --admin-token "$(cat ~/given/boxadmin)"'
check "release 0.2.0 answers" person "$OWNUP"
person 'bash /tmp/ask.sh chats ~/chats > ~/chats.was; sha256sum ~/.config/systemd/user/subrouter.service ~/.config/systemd/user/subrouter.service.d/* ~/.config/subrouter/cloud.json ~/.subrouter/*.json ~/.codex/config.toml | grep -v "sessions\|holds\|usage\|routing" > ~/before'
root "$STORED; $LOGINS > /root/logins"
check "its chats are answered, two of them by the box, with a token and without" person 'cat ~/chats.was ~/before; ! grep -v " by-" ~/chats.was && [ "$(grep -c "^far. by-far" ~/chats.was)" = 2 ]'
[ "$FAILS" = 0 ] || return 1
goes() { check "$1: it answers" person "$OWNUP"; settled "$1" person; }
TAKEN='python3 -c "
import json; c = json.load(open(\"/home/person/.subrouter/config.json\")); b = c[\"boxes\"][0]
assert c[\"accounts\"] == {\"owner@example.com\": {\"keep\": 0.2}} and c[\"turns_per_account\"] == 20 and c[\"claim_resets\"] is True and \"token\" not in c, c.keys()
assert (b[\"name\"], b[\"address\"], b[\"near\"], len(b[\"pin\"]), b[\"token\"]) == (\"box\", \"https://100.64.0.9:31416\", \"100.64.0.9\", 64, open(\"/home/person/given/boxproxy\").read())"'
FRESH='systemctl --user stop subrouter; rm -f ~/.subrouter/config*.json ~/.subrouter/access-tokens.json'
person 'cp /tmp/subrouter ~/.local/bin/new && mv ~/.local/bin/new ~/.local/bin/subrouter && systemctl --user reset-failed && systemctl --user restart subrouter'
goes "this build in the place of the file"
check "the box, kept accounts, turns and resets are taken over, and no token is asked here" person "$TAKEN"
check "sr status names the one thing that is left, with its command" person 'sr status | grep "From before" | tee /dev/stderr > ~/left; [ "$(wc -l < ~/left)" = 1 ] && grep "subrouter token mint <this machine> --role admin" ~/left'
check "the files of before are as they were" person 'sha256sum -c --quiet ~/before'
person 'cp /srv/0.2.0/subrouter_0.2.0_linux_amd64 ~/.local/bin/new && chmod 755 ~/.local/bin/new && mv ~/.local/bin/new ~/.local/bin/subrouter && systemctl --user reset-failed && systemctl --user restart subrouter'
goes "release 0.2.0 put back"
person "$FRESH; systemctl --user reset-failed; systemctl --user start subrouter"
check "this build by the line that a person types, which names the next one" person "systemctl --user reset-failed; $(typed latest 0.3.0) | tee /dev/stderr | grep -A1 'The daemon goes on in the build of before' | grep 'subrouter setup'"
check "no older one answers to sr" person '[ "$(readlink -f ~/bin/sr)" = "$(readlink -f ~/.local/bin/subrouter)" ] && ~/bin/sr version | grep -vF 0.2.0'
check "and that one" person 'subrouter setup --yes | tee /dev/stderr | grep "has these settings of before now"'
goes "this build by sr setup"
check "the box, kept accounts, turns and resets are taken over again" person "$TAKEN"
box /tmp/subrouter
goes "the box in this build as well"
check "the pool of the box is read with the token that its laptop has" person 'curl -fsk -H "Authorization: Bearer $(cat ~/given/boxproxy)" https://100.64.0.9:31416/_subrouter/usage-status | grep "\"far\""'
check "sr update to release 0.2.0 changes nothing, and says how to go back" person '! sr update /srv/0.2.0/subrouter_0.2.0_linux_amd64 > ~/said 2>&1; cat ~/said; [ "$(wc -l < ~/said)" = 1 ] && grep "and then sr daemon restart" ~/said'
check "release 0.2.0 by the same line, and sr daemon restart" person "$(typed latest 0.2.0) && sr daemon restart && sr version | grep ' 0.2.0 '"
goes "release 0.2.0 beside its box in this build"
box /srv/0.2.0/subrouter_0.2.0_linux_amd64
goes "release 0.2.0 on both"
check "with the settings that it had" person 'diff <(grep "drop-in\|Environment" ~/.config/systemd/user/subrouter.service.d/override.conf) <(systemctl --user cat subrouter | grep Environment= | grep -v HOME=) && curl -fs http://127.0.0.1:31415/_subrouter/health | tr -d " \n" | grep "\"auto_reset\":{\"mode\":\"real\""'
[ "$FAILS" = 0 ]
}

# All at once, since none knows of another.
ALL="own server"; [ -z "$OLD" ] || ALL="$ALL upstreams_server upstreams_person"; [ -z "$RELEASE" ] || ALL="$ALL releases_server releases_person"
ALL=${MACHINES:-$ALL}
for one in $ALL; do ($one) > "$SAID/$one" & RUNS="${RUNS:-} $!"; done
FAILED=0; for run in $RUNS; do wait "$run" || FAILED=1; done
for one in $ALL; do cat "$SAID/$one"; done
[ "$FAILED" = 0 ] && echo "NEW INSTALL PASSED" || { echo "NEW INSTALL FAILED"; exit 1; }

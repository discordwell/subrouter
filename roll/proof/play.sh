#!/usr/bin/env bash
# play.sh <kit folder with builds/ and names> <part>: roll.py against a box with systemd and sshd in a container, from a laptop in another. The two
# share a network without a way out. Six agents ask the box all the time, and the providers are made up. Nothing of any real machine is used.
set -uo pipefail
KIT=$1 PART=$2 HERE=$(cd "$(dirname "$0")" && pwd -P); . "$KIT/names"; OLD=$BUILD1 NEW=$BUILD2
FAILS=0 IMAGE=roll-proof
docker build -q -t $IMAGE "$HERE" >/dev/null || exit 2
docker network create --internal --subnet 203.0.113.0/24 roll >/dev/null || exit 2
hosts=(); for h in api.anthropic.com claude.ai console.anthropic.com platform.claude.com api.openai.com auth.openai.com chatgpt.com; do hosts+=(--add-host "$h:127.0.0.1"); done
for m in box:2 laptop:3; do docker run -d --name ${m%:*} --hostname ${m%:*} --network roll --ip 203.0.113.${m#*:} "${hosts[@]}" --privileged --cgroupns=private --tmpfs /run --tmpfs /run/lock $IMAGE >/dev/null || exit 2; done
box() { docker exec -i box bash -c "$1"; }
root() { docker exec -i laptop bash -c "$1"; }
me() { docker exec -i -u ubuntu -w /home/ubuntu -e HOME=/home/ubuntu -e USER=ubuntu laptop bash -c "$1"; }
check() { local what=$1; shift; if "$@"; then echo "  PASS $what"; else echo "  FAIL $what"; FAILS=$((FAILS + 1)); fi; }
wait_for() { for _ in $(seq "$1"); do "$2" "$3" >/dev/null 2>&1 && return 0; sleep 1; done; return 1; }
for m in box root; do wait_for 60 $m 'systemctl is-system-running | grep -E "running|degraded"' || { echo "$m never came up"; exit 2; }; done
check "nothing in here reaches the internet" root '! curl -sm5 -o /dev/null https://api.github.com && ! curl -sm5 -o /dev/null https://1.1.1.1'

echo "== a box as it is today: $OLD, supervised"
docker cp -q "$HERE/world.py" box:/root/world.py; docker cp -q "$KIT/builds/$OLD/subrouter-linux-amd64" box:/usr/local/bin/subrouter; docker cp -q "$KIT/builds/$OLD/ops/deploy/lightsail/deploy-box.sh" box:/tmp/deploy-box.sh
box 'set -e; mkdir -p /run/sshd; chmod 755 /usr/local/bin/subrouter /tmp/deploy-box.sh; systemd-run -q --unit=provider python3 /root/world.py provider
cp /usr/local/bin/subrouter /root/sr
printf "%s\n" admin-token import-token proxy-token | /root/sr install-systemd --addr 203.0.113.2:31415 --start=false --admin-token-stdin --account-import-token-stdin --proxy-token-stdin --extra-args "--public-addr 0.0.0.0:31416"
echo SUBROUTER_SELF_START_WEEK=0 >> /etc/default/subrouter
[ '"$PART"' = good ] || sed -i "s/^SUBROUTER_SR_SWITCH_INTERVAL=.*/SUBROUTER_SR_SWITCH_INTERVAL=2m/" /etc/default/subrouter; grep SWITCH /etc/default/subrouter
python3 /root/world.py account /var/lib/subrouter/codex/accounts; chown -R subrouter: /var/lib/subrouter; chmod -R go-rwx /var/lib/subrouter/codex
systemctl enable -q subrouter.socket subrouter.service; systemctl start subrouter.socket subrouter.service' || exit 2
wait_for 60 box 'curl -fs -m 2 http://203.0.113.2:31415/_subrouter/health' || { box 'journalctl -u subrouter -n 40 --no-pager'; exit 2; }
box 'python3 /root/world.py import 203.0.113.2:31415' || exit 2
docker exec -i -u ubuntu box bash -c 'cp /usr/local/bin/subrouter /tmp/b && DRAIN_GRACE_SECONDS=20 READY_WAIT_SECS=20 bash /tmp/deploy-box.sh $(sha256sum /tmp/b | cut -c1-64) - /tmp/b' | tail -3
box 'curl -fs --unix-socket /var/lib/subrouter/supervisor.sock http://x/_subrouter/supervisor-status >/dev/null' || { echo "the box is not supervised"; exit 2; }
mint() { box "cd /root && ./sr token mint $1 --role $2 --sessions /var/lib/subrouter/sessions.json 2>/dev/null" | grep -o 'srk_[0-9a-f]*'; }
PEER=$(mint laptop-peer peer) ADMIN=$(mint laptop-admin admin) AGENTS=$(mint agents membership) PIN=$(box 'cd /root && ./sr fingerprint --sessions /var/lib/subrouter/sessions.json' | grep -oE '[0-9a-f]{64}')

echo "== the laptop: a daemon of its own that knows the box, the real Claude Code and Codex, and roll.py"
docker cp -q "$KIT/builds/$OLD/subrouter-linux-amd64" laptop:/usr/local/bin/subrouter; docker cp -q "$HERE/world.py" laptop:/world.py; docker cp -q "$HERE/.." laptop:/home/ubuntu/roll-kit; docker cp -q "$KIT/builds" laptop:/home/ubuntu/roll-kit/builds
root "set -e; chmod 755 /usr/local/bin/subrouter; chown -R ubuntu: /home/ubuntu; su ubuntu -c 'ssh-keygen -q -t ed25519 -N \"\" -f ~/.ssh/id_ed25519'"
root 'cat /home/ubuntu/.ssh/id_ed25519.pub' | docker exec -i -u ubuntu box bash -c 'mkdir -p -m 700 ~/.ssh && cat > ~/.ssh/authorized_keys && chmod 600 ~/.ssh/authorized_keys'
me 'set -e; mkdir -p bin .local/bin .subrouter/codex Library/LaunchAgents Library/Logs .claude .codex; ln -sf /usr/local/bin/subrouter bin/sr; ln -sf $(command -v claude) .local/bin/claude; ln -sf $(command -v codex) .local/bin/codex
printf "Host box\n  HostName 203.0.113.2\n  StrictHostKeyChecking accept-new\n" > .ssh/config; printf "box box box\nlaptop laptop\n" > roll-kit/machines; mkdir -p roll-kit/before roll-kit/logs
head -c 32 /dev/urandom | base64 > .subrouter/codex/remote.key; chmod 600 .subrouter/codex/remote.key
python3 -c "import plistlib; plistlib.dump({\"ProgramArguments\": [\"/usr/local/bin/subrouter\", \"serve\", \"--addr\", \"127.0.0.1:31415\"], \"StandardErrorPath\": \"/home/ubuntu/Library/Logs/subrouter.err.log\"}, open(\"Library/LaunchAgents/ai.manaflow.subrouter.plist\", \"wb\"))"' || exit 2
me "umask 077; echo '{\"peers\":[{\"name\":\"box\",\"url\":\"https://203.0.113.2:31416\",\"token\":\"$PEER\",\"fingerprint\":\"$PIN\"}]}' > .subrouter/remote-pools.json; echo '{\"servers\":[{\"name\":\"box\",\"url\":\"http://203.0.113.2:31415\",\"adminToken\":\"$ADMIN\"}]}' > .subrouter/codex/servers.json"
root 'systemd-run -q --unit=daemon -p User=ubuntu -p StandardError=append:/home/ubuntu/Library/Logs/subrouter.err.log -E HOME=/home/ubuntu -E SUBROUTER_REMOTE_POOLS_FILE=/home/ubuntu/.subrouter/remote-pools.json /usr/local/bin/subrouter serve --addr 127.0.0.1:31415'
wait_for 90 me 'curl -fs -m 9 http://127.0.0.1:31415/_subrouter/peers/usage-status | grep -c willow' || { me 'curl -s http://127.0.0.1:31415/_subrouter/peers/usage-status | head -c 600; tail -20 Library/Logs/subrouter.err.log'; exit 2; }
systemd=$(root "systemd-run -q --unit=agents python3 /world.py load https://203.0.113.2:31416 $AGENTS /tmp/seen.json /tmp/stop" 2>&1); [ -z "$systemd" ] || echo "$systemd"

runs() { box 'curl -s -m 5 http://203.0.113.2:31415/_subrouter/health' | python3 -c 'import json,sys; print(json.load(sys.stdin)["build"]["commit"])' 2>/dev/null; }
is() { local r; r=$(runs); [ -n "$r" ] && [ "${1:0:12}" = "$r" ] || { echo "       the box runs $r"; return 1; }; }
exactly() { [ "$(box 'sha256sum < /proc/$(curl -s --unix-socket /var/lib/subrouter/supervisor.sock http://x/_subrouter/supervisor-status | python3 -c "import json,sys; print(json.load(sys.stdin)[\"active_worker\"][\"pid\"])")/exe')" = "$(sha256sum < "$KIT/builds/$1/subrouter-linux-amd64")" ]; }
roll() { # what, wanted beginning of the last line, then roll.py's words
  local what=$1 want=$2; shift 2; echo "== $what: roll.py $*"; me "cd roll-kit && ${WITH:-A=} python3 roll.py $*" > /tmp/roll.txt 2>&1; RC=$?; sed 's/^/  | /' /tmp/roll.txt; LAST=$(tail -1 /tmp/roll.txt | cut -c10-)
  check "the last line begins with $want" eval '[[ $LAST == "$want"* ]]'; check "and the exit code goes with it" eval '[ $RC = $([[ $LAST == STOP* ]] && echo 1 || echo 0) ]'
}
seen() { echo "  what the agents got, by the minute:"; root 'cat /tmp/seen.json' | python3 -c 'import json,sys; [print("    ", m, dict(c)) for m, c in list(json.load(sys.stdin).items())[-'"${1:-6}"':]]'; }
FAST="ROLL_NOW='2026-12-25 09:00' ROLL_MINUTES=2"
sleep 20; seen
. "$HERE/part-$PART.sh"
box 'journalctl -u subrouter --no-pager -o cat | grep -E "panic|ERROR" | cut -c1-200 | sort | uniq -c | sort -rn | head -5' | sed 's/^/    log: /'
[ "$FAILS" = 0 ] && echo "PART $PART PASSED" || echo "PART $PART FAILED: $FAILS check(s)"
[ "$FAILS" = 0 ]

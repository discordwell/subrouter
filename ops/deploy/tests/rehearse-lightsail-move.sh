#!/usr/bin/env bash
# Rehearse a move of lightsail/box.py (PATCHES §155) with a real systemd, sshd, rsync and daemon on
# both machines, in throwaway Docker containers and nowhere else:
#
#   bash ops/deploy/tests/rehearse-lightsail-move.sh <linux-build>
#
# <linux-build> is a build of this tree for Docker's own architecture. Three containers share a
# private network: `box` and `box-2` are Ubuntu 24.04 with systemd, and `laptop` runs box.py and
# push-box.sh. Only AWS and Tailscale are stand-ins: `aws` is lightsail_world.py's, which moves the
# static address between the containers, and `tailscaled` puts the address in its state file on the
# loopback interface.
#
# One PASS or FAIL per check, the longest time a client at the static address got no answer, and one
# REHEARSAL line. KEEP=1 keeps the containers.
set -uo pipefail
[ $# = 1 ] || { sed -n '2,7p' "$0" >&2; exit 2; }
REPO=$(cd "$(dirname "$0")/../../.." && pwd -P)
NET=sr-lightsail-$$ IMAGE=subrouter-lightsail-rehearsal FAILS=0 TMP=$(mktemp -d)
trap '[ -n "${KEEP:-}" ] || { docker rm -f $NET-laptop $NET-box $NET-box-2; docker network rm $NET; } >/dev/null 2>&1; rm -rf "$TMP"' EXIT

mkdir "$TMP/image"
cat > "$TMP/image/tailscaled" <<'SH'
#!/bin/sh
# Stands in for tailscaled: whoever holds the state file has its address.
a=$(cat /var/lib/tailscale/tailscaled.state 2>/dev/null)
[ -z "$a" ] || ip addr replace "$a/32" dev lo
trap '[ -z "$a" ] || ip addr del "$a/32" dev lo; exit 0' TERM
sleep infinity & wait
SH
cat > "$TMP/image/tailscale" <<'SH'
#!/bin/sh
case "$1" in
  up) echo 100.64.0.10 > /var/lib/tailscale/tailscaled.state; systemctl restart tailscaled ;;
  status) [ -s /var/lib/tailscale/tailscaled.state ] && systemctl is-active -q tailscaled ;;
  ip) systemctl is-active -q tailscaled && cat /var/lib/tailscale/tailscaled.state ;;
esac
SH
printf '[Service]\nExecStart=/usr/sbin/tailscaled\n[Install]\nWantedBy=multi-user.target\n' > "$TMP/image/tailscaled.service"
# No swap on the Docker host, and no network to install from.
printf '#!/bin/sh\nexit 0\n' > "$TMP/image/nothing"
ssh-keygen -q -t ed25519 -N '' -f "$TMP/image/admin"
cat > "$TMP/image/Dockerfile" <<'DOCKERFILE'
FROM ubuntu:24.04
RUN apt-get update -q && DEBIAN_FRONTEND=noninteractive apt-get install -yq --no-install-recommends \
  systemd systemd-sysv dbus curl sudo python3 iproute2 iputils-arping procps util-linux openssl openssh-server rsync ethtool >/dev/null && \
  echo 'ubuntu ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/ubuntu && mkdir -p /var/lib/tailscale /root/.ssh
COPY tailscaled /usr/sbin/tailscaled
COPY tailscale /usr/bin/tailscale
COPY tailscaled.service /usr/lib/systemd/system/tailscaled.service
COPY nothing /usr/local/bin/fallocate
COPY nothing /usr/local/bin/mkswap
COPY nothing /usr/local/bin/swapon
COPY admin /root/.ssh/admin
COPY admin.pub /root/.ssh/authorized_keys
RUN chmod 755 /usr/sbin/tailscaled /usr/bin/tailscale /usr/local/bin/* && chmod 600 /root/.ssh/* && touch /swapfile && systemctl enable tailscaled ssh
CMD ["/sbin/init"]
DOCKERFILE
docker build -q -t $IMAGE "$TMP/image" >/dev/null || exit 2
docker network create --internal --subnet 172.26.0.0/24 $NET >/dev/null || exit 2
machine() { docker run -d --name "$NET-$1" --hostname "$1" --network $NET --ip "$2" --privileged --cgroupns=private --tmpfs /run --tmpfs /run/lock $IMAGE >/dev/null; }
machine box 172.26.0.11 && machine box-2 172.26.0.12 && machine laptop 172.26.0.2 || exit 2

on() { local c=$1; shift; docker exec -i "$NET-$c" bash -c "$*"; }
laptop() { on laptop "cd /repo && $*"; }
check() { local what=$1; shift; if "$@"; then echo "  PASS $what"; else echo "  FAIL $what"; FAILS=$((FAILS + 1)); fi; }
until_true() { local n=$1; shift; for _ in $(seq "$n"); do "$@" >/dev/null 2>&1 && return 0; sleep 1; done; return 1; }
for c in box box-2 laptop; do until_true 90 on $c 'systemctl is-active ssh' || { echo "$c never came up"; exit 2; }; done

on laptop 'mkdir -p /repo/ops/deploy; ssh-keygen -q -t ed25519 -N "" -f /root/.ssh/id_ed25519; echo "Include ~/.config/subrouter/boxes/*.ssh_config" > /root/.ssh/config'
docker cp -q "$REPO/ops/deploy/lightsail" "$NET-laptop:/repo/ops/deploy/"; docker cp -q "$REPO/ops/deploy/tests/lightsail_world.py" "$NET-laptop:/repo/"
docker cp -q "$1" "$NET-laptop:/repo/subrouter"
# AWS, for containers: an instance is a container at a fixed address, and the static address is one more on it.
docker exec -i "$NET-laptop" bash -c 'cat > /usr/local/bin/aws; chmod 755 /usr/local/bin/aws; chmod 1777 /tmp' <<'PY'
#!/usr/bin/python3
import json, os, subprocess, sys
sys.path.insert(0, "/repo")
from lightsail_world import World
STATIC = "172.26.0.100"

def root(name, command, text=None):
    i = w.a["instances"][name]
    return subprocess.run(["ssh", "-i", "/root/.ssh/admin", "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "LogLevel=ERROR",
                           "root@" + i["privateIpAddress"], command], input=text, universal_newlines=True, check=True)

class Containers(World):
    def new_instance(self, o, blueprint):
        i, folder = super().new_instance(o, blueprint)
        i.update(publicIpAddress=i["privateIpAddress"], own=i["privateIpAddress"])
        return i, folder
    def aws_create_instances(self, o):
        root(self.new_instance(o, o["blueprint-id"])[0]["name"], "sh -e", o["user-data"])
    def aws_allocate_static_ip(self, o):
        super().aws_allocate_static_ip(o)
        self.a["static_ips"][o["static-ip-name"]]["ipAddress"] = STATIC
    def aws_detach_static_ip(self, o):
        had = self.a["static_ips"][o["static-ip-name"]]["attachedTo"]
        super().aws_detach_static_ip(o)
        root(had, "ip addr del %s/24 dev eth0" % STATIC)
    def aws_attach_static_ip(self, o):
        super().aws_attach_static_ip(o)
        root(o["instance-name"], "ip addr add %s/24 dev eth0 && arping -q -c 2 -A -I eth0 %s" % (STATIC, STATIC))
        subprocess.run(["ip", "neigh", "flush", "all"])

if not os.path.exists("/world/aws.json"):
    os.makedirs("/world", exist_ok=True)
    json.dump({"count": 0, "login": 1, "instances": {}, "static_ips": {}, "snapshots": {}}, open("/world/aws.json", "w"))
w = Containers("/world")
sys.exit(w.aws(sys.argv[1:]))
PY

BOX=ops/deploy/lightsail/box.py
health='curl -sk -m 1 -o /dev/null -w "%{http_code}" https://172.26.0.100:31416/_subrouter/health'
answers() { [ "$(laptop "$health")" = 200 ]; }
echo "== a new box"
laptop "$BOX create box --plan small_3_0 --region us-east-1"; check "create" [ $? = 0 ]
laptop "SUBROUTER_PUBLIC_PORT=31416 ops/deploy/lightsail/push-box.sh bootstrap /repo/subrouter --host box-public > /tmp/bootstrap.log 2>&1"
check "bootstrap" [ $? = 0 ] || on laptop 'tail -20 /tmp/bootstrap.log'
laptop 'aws lightsail open-instance-public-ports --region us-east-1 --instance-name box --port-info fromPort=31416,toPort=31416,protocol=TCP' >/dev/null
check "it serves at the static address" answers
laptop "READY_WAIT_SECS=5 ops/deploy/lightsail/push-box.sh deploy /repo/subrouter --host box-public > /tmp/deploy.log 2>&1"
check "a deploy moves it under the supervisor" on box 'systemctl cat subrouter.service | grep -q "supervise --addr"' || on laptop 'tail -30 /tmp/deploy.log'
on laptop 'grep TRACE /tmp/deploy.log'
check "and finds the provider route on both listeners" on laptop '[ "$(grep -c "TRACE /v1/messages -> 405" /tmp/deploy.log)" = 2 ]'
check "it serves at the static address" answers
on box 'mkdir -p /var/lib/subrouter/deep; echo first > /var/lib/subrouter/deep/file; echo gone > /var/lib/subrouter/deep/later; chown -R subrouter: /var/lib/subrouter/deep'
echo "== prepare"
laptop "$BOX resize box --plan medium_3_0 --prepare"; check "prepare" [ $? = 0 ]
check "the old daemon still serves" answers
check "the new daemon is off, and systemd will not start it" on box-2 'systemctl start subrouter.service tailscaled.service; sleep 1; ! pgrep -x subrouter && ! systemctl is-active -q tailscaled' 2>/dev/null
on box 'echo second > /var/lib/subrouter/deep/file; rm /var/lib/subrouter/deep/later'
echo "== resize"
docker exec -d "$NET-laptop" bash -c 'while :; do printf "%s %s\n" "$(date +%s.%N)" "$('"$health"')"; sleep 0.2; done > /tmp/clients'
laptop "$BOX resize box --plan medium_3_0"; check "resize" [ $? = 0 ]
check "it serves at the static address" answers
laptop 'python3 -' <<'PY'
rows = [l.split() for l in open("/tmp/clients") if len(l.split()) == 2]
gap = last = 0
for t, code in rows:
    if code == "200":
        gap = max(gap, float(t) - last) if last else 0
        last = float(t)
print("  the longest time with no answer during the move: %.1f seconds" % gap)
PY
check "the new machine has the state as it was at the stop" on box-2 '[ "$(cat /var/lib/subrouter/deep/file)" = second ] && [ ! -e /var/lib/subrouter/deep/later ] && [ "$(stat -c %U /var/lib/subrouter/deep/file)" = subrouter ]'
check "its daemon runs as a service, and starts at boot" on box-2 'systemctl is-active -q subrouter.service && systemctl is-enabled -q subrouter.service subrouter.socket'
check "ssh knows the box by the same host key" laptop 'ssh -o BatchMode=yes box-public hostname | grep -x box-2'
check "the key of the move is gone" on box-2 '! ls /root/.ssh/subrouter-move*' 2>/dev/null
check "and it opens nothing on the old one" on box '! grep subrouter-move /home/ubuntu/.ssh/authorized_keys'
check "the old daemon is off, and systemd will not start it" on box 'systemctl start subrouter.socket subrouter.service tailscaled.service; sleep 1; ! pgrep -x subrouter && ! systemctl is-active -q tailscaled' 2>/dev/null
docker restart "$NET-box" >/dev/null; until_true 90 on box 'systemctl is-active ssh'; sleep 3
check "nor at its next boot" on box '! pgrep -x subrouter && ! systemctl is-active -q tailscaled'
docker restart "$NET-box-2" >/dev/null; until_true 90 on box-2 'systemctl is-active ssh'; on box-2 'ip addr replace 172.26.0.100/24 dev eth0'
check "the new one serves after its next boot" until_true 60 answers
echo "== back"
on box-2 'echo third > /var/lib/subrouter/deep/file'
laptop "$BOX back box"; check "back" [ $? = 0 ]
check "it serves at the static address" answers
check "with the state as it was by then" on box '[ "$(cat /var/lib/subrouter/deep/file)" = third ] && pgrep -x subrouter >/dev/null'
check "and the other daemon is off" on box-2 '! pgrep -x subrouter'
[ "$FAILS" = 0 ] && echo "REHEARSAL ok" || { echo "REHEARSAL failed: $FAILS"; exit 1; }

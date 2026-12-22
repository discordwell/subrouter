#!/bin/sh
# Measures what a turn waits for on a client machine's link to a box: upload
# time and first byte for a 4 MB body at 90 ms round trip, in a container with
# two network namespaces and a delayed link. Needs Docker. Usage:
#   internal/relay/link-cost.sh [round trip ms] [rate, such as 40mbit]
set -eu
here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
root=$(CDPATH='' cd -- "$here/../.." && pwd)
rtt=${1:-90} rate=${2:-}
work=$(mktemp -d) && trap 'rm -rf "$work"' EXIT
arch=$(docker version -f '{{.Server.Arch}}')
(cd "$root" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go test -c -o "$work/link" ./internal/relay)
# A conversation about code: this repository's own text, 4 MB of it.
(cd "$root" && cat ops/PATCHES.md internal/proxy/proxy.go internal/proxy/*_test.go 2> /dev/null) | head -c 3700000 > "$work/text"
cat > "$work/run.sh" <<'RUN'
set -eu
apk add -q iproute2 > /dev/null
ip netns add box; ip link add dev near type veth peer name far; ip link set dev far netns box
ip addr add 10.9.0.1/24 dev near; ip link set dev near up
ip -n box addr add 10.9.0.2/24 dev far; ip -n box link set dev far up; ip -n box link set dev lo up; ip link set dev lo up
half=$((RTT / 2))
tc qdisc add dev near root netem delay "${half}ms" limit 100000 ${RATE:+rate $RATE}
ip netns exec box tc qdisc add dev far root netem delay "${half}ms" limit 100000
# No connection inherits what an earlier one learned of the path.
sysctl -qw net.ipv4.tcp_no_metrics_save=1
export LINK_PIN=/tmp/pin LINK_TEXT=/work/text
LINK_BOX=10.9.0.2:8443 ip netns exec box /work/link -test.run '^TestLinkBox$' -test.timeout 0 > /dev/null 2>&1 &
until [ -s /tmp/pin ]; do sleep 0.2; done
for idle in 1 0; do
  sysctl -qw net.ipv4.tcp_slow_start_after_idle=$idle
  LINK_LABEL="round trip $RTT ms${RATE:+, $RATE}, tcp_slow_start_after_idle=$idle" LINK_CLIENT=10.9.0.2:8443 \
    /work/link -test.run '^TestLinkClient$' -test.timeout 20m | grep -v '^PASS$'
done
RUN
# Through a pipe: the Docker machine may not see this one's temporary folder.
tar -C "$work" -cf - link text run.sh |
  docker run -i --rm --privileged -e RTT="$rtt" -e RATE="$rate" alpine:3.20 sh -c 'mkdir /work && tar -C /work -xf - && sh /work/run.sh'

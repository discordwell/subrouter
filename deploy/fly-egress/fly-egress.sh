#!/usr/bin/env bash
# Exits for Codex in other regions, on Fly.io: one small machine per region, each on your tailnet as fly-egress-<region> with
# tag:egress, serving CONNECT on port 3128. README.md beside this file has the steps.
#
#   fly-egress.sh build               build the image and push it
#   fly-egress.sh up REGION...        make the machines that are missing
#   fly-egress.sh update REGION...    move machines to the image
#   fly-egress.sh status              the machines, and which of them the tailnet sees
#   fly-egress.sh proxies             the value of SUBROUTER_CODEX_EGRESS_PROXIES
#   fly-egress.sh destroy REGION      remove one region's machine and its volume
#
# FLY_EGRESS_APP names the Fly app, FLY_EGRESS_ORG its organization (personal), FLY_EGRESS_IMAGE_TAG the image (v1).
set -euo pipefail

APP="${FLY_EGRESS_APP:-}"
ORG="${FLY_EGRESS_ORG:-personal}"
IMAGE_TAG="${FLY_EGRESS_IMAGE_TAG:-v1}"
IMAGE="registry.fly.io/${APP}:${IMAGE_TAG}"
HERE="$(cd "$(dirname "$0")" && pwd)"

die() { echo "fly-egress: $*" >&2; exit 1; }

ensure_app() {
  fly apps list -o "$ORG" --json | jq -e --arg a "$APP" 'any(.[]; .Name == $a)' >/dev/null \
    || fly apps create "$APP" -o "$ORG" >/dev/null
}

machine_in_region() {
  fly machines list -a "$APP" --json | jq -r --arg r "$1" '[.[] | select(.region == $r)][0].id // empty'
}

cmd_build() {
  ensure_app
  fly deploy "$HERE" -a "$APP" --build-only --push --image-label "$IMAGE_TAG" \
    --config /dev/null --dockerfile "$HERE/Dockerfile"
}

cmd_up() {
  local region volume
  ensure_app
  for region in "$@"; do
    if [ -n "$(machine_in_region "$region")" ]; then
      echo "fly-egress: $region already has a machine"; continue
    fi
    volume="$(fly volumes list -a "$APP" --json | jq -r --arg r "$region" \
      '[.[] | select(.region == $r and .name == "ts_state" and (.attached_machine_id // "") == "")][0].id // empty')"
    if [ -z "$volume" ]; then
      volume="$(fly volumes create ts_state -a "$APP" -r "$region" -s 1 -y --json | jq -r .id)"
    fi
    fly machine run "$IMAGE" -a "$APP" -r "$region" --name "egress-$region" \
      --vm-size shared-cpu-1x --vm-memory 256 --restart always \
      -v "$volume:/var/lib/tailscale" --detach >/dev/null
    echo "fly-egress: started $region"
  done
}

cmd_update() {
  local region id
  for region in "$@"; do
    id="$(machine_in_region "$region")"
    [ -n "$id" ] || { echo "fly-egress: no machine in $region"; continue; }
    fly machine update "$id" -a "$APP" --image "$IMAGE" --yes >/dev/null
    echo "fly-egress: $region now runs $IMAGE"
  done
}

# The exits that this machine sees on the tailnet, as lines of {name, online}.
exits() {
  tailscale status --json | jq -c '.Peer // {} | .[] | select((.Tags // []) | index("tag:egress"))
    | {name: (.DNSName | split(".")[0]), online: .Online}'
}

cmd_status() {
  fly machines list -a "$APP" --json | jq -r '.[] | [.region, .id, .state] | @tsv'
  echo "--- on the tailnet"
  exits
}

cmd_proxies() {
  exits | jq -rs '[.[] | select(.online) | "http://\(.name):3128"] | sort | join(",")'
}

cmd_destroy() {
  local region="$1" id volume
  id="$(machine_in_region "$region")"
  [ -n "$id" ] || die "no machine in $region"
  fly machine destroy "$id" -a "$APP" --force
  fly volumes list -a "$APP" --json | jq -r --arg r "$region" '.[] | select(.region == $r and .name == "ts_state") | .id' \
    | while read -r volume; do fly volumes destroy "$volume" -a "$APP" -y; done
}

verb="${1:-}"
[ "$#" -eq 0 ] || shift
case "$verb" in
  build|up|update|status|destroy) [ -n "$APP" ] || die "set FLY_EGRESS_APP to the name of the Fly app" ;;
esac
case "$verb" in
  up|update|destroy) [ "$#" -gt 0 ] || die "$verb needs a region, such as fra" ;;
esac
case "$verb" in
  build|up|update|status|proxies|destroy) "cmd_$verb" "$@" ;;
  *) sed -n '2,12p' "$0"; exit 2 ;;
esac

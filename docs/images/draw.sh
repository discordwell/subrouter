#!/bin/sh
# Draw the pictures in README.md again: sh docs/images/draw.sh
#
# It builds sr and draw.go for Linux, then runs both in a container with no
# network and a home folder of its own, so no real account or daemon is read.
# The accounts in the pictures are invented; accounts() in draw.go holds them.
set -eu
root=$(CDPATH='' cd -- "$(dirname -- "$0")/../.." && pwd)
work="$root/bin/draw" # git ignores bin/, and Docker on a Mac may share only the home folder
rm -rf "$work"
mkdir -p "$work/out"
arch=$(docker version --format '{{.Server.Arch}}')
cd "$root"
GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -o "$work/sr" ./cmd/subrouter
GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -o "$work/draw" docs/images/draw.go
docker run --rm --network none --user "$(id -u):$(id -g)" -e HOME=/tmp -v "$work:/work" \
	debian:bookworm-slim /work/draw /work/sr /work/out
cp "$work"/out/*.svg "$root/docs/images/"
rm -rf "$work"

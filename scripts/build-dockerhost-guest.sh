#!/usr/bin/env bash
# Builds the program y-cluster puts in a dockerhost guest (cmd/dockerhost-remote-only)
# into pkg/dockerhost/guest/bin, which is not checked in. `go build ./cmd/y-cluster`
# embeds what is there; without it `y-cluster dockerhost provision` fails and names
# this script. Run it again after changing pkg/dockerhost/remoteonly.
set -euo pipefail
cd "$(dirname "$0")/.."

out=pkg/dockerhost/guest/bin
mkdir -p "$out"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# The qemu guest is amd64, Apple's arm64.
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -ldflags "-s -w" \
    -o "$tmp/$arch" ./cmd/dockerhost-remote-only
  gzip -9nc "$tmp/$arch" >"$tmp/$arch.gz"
  mv "$tmp/$arch.gz" "$out/remote-only-linux-$arch.gz"
done

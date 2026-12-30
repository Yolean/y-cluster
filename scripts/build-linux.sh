#!/usr/bin/env bash
# Builds the y-cluster binary for the platforms of its image into
# cmd/y-cluster/target/<os>/<arch>/y-cluster, where cmd/y-cluster/contain.yaml
# picks them up.
#
# $VERSION, if non-empty, is the version the binary reports, as CI sets
# main.version from the tag; otherwise main.go's default stays.
# $TARGET_DIR replaces cmd/y-cluster/target (relative to the repo root) and
# $PLATFORMS the space-separated platforms; test.sh builds one platform into a
# temporary directory to check the version handling.
set -euo pipefail
cd "$(dirname "$0")/.."

target=${TARGET_DIR:-cmd/y-cluster/target}
read -ra platforms <<<"${PLATFORMS:-linux/amd64 linux/arm64}"

ldflags="-s -w"
if [ -n "${VERSION:-}" ]; then
  ldflags+=" -X main.version=$VERSION"
fi

# Embedded in every binary, whatever its platform.
scripts/build-dockerhost-guest.sh

for p in "${platforms[@]}"; do
  CGO_ENABLED=0 GOOS=${p%/*} GOARCH=${p#*/} go build -trimpath \
    -ldflags "$ldflags" \
    -o "$target/$p/y-cluster" ./cmd/y-cluster
done

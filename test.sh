#!/usr/bin/env bash
# test.sh -- run every test this host can support, in one shot.
#
# Always:
#   the dockerhost guest's helper, which y-cluster embeds
#   unit tests (no build tags) + go vet
#   golangci-lint, if installed (CI installs it; dev machines opt in)
#   lint of every shell script, if shellcheck is installed
#   y-cluster binary build + smoke test (the same script the
#   release pipeline runs against the published archive)
#
# If Apple's container services run (macOS 26):
#   e2e tests of the applecontainer provisioner and, with the docker CLI,
#   of the dockerhost on it
#
# If Docker is reachable:
#   e2e tests against a kwok container in Docker
#   e2e tests against the k3s-in-docker provisioner
#
# If /dev/kvm + qemu-system-x86_64 are present:
#   e2e tests against the qemu provisioner (bundled into the same
#   `go test` invocation since e2e build tags compose)
#   the appliance export/import round trip, with the hook fixture in
#   testdata/appliance-hooks standing in for a downstream repo
#
# Run from the repo root or any subdir; the script cd's to its own
# directory first so it works either way.
set -euo pipefail

cd "$(dirname "$0")"

# Unit tests must never touch the operator's kubeconfig. They run
# against a sentinel file instead, and any write to it is a failure.
sentinel=$(mktemp)
printf 'apiVersion: v1\nkind: Config\nclusters:\n- name: y-cluster\n  cluster:\n    server: https://127.0.0.1:6443\ncontexts:\n- name: local\n  context:\n    cluster: y-cluster\n    user: y-cluster\nusers:\n- name: y-cluster\n  user: {}\n' > "$sentinel"
sentinel_sum=$(sha256sum "$sentinel")

echo "==> dockerhost guest helper"
scripts/build-dockerhost-guest.sh

echo
echo "==> unit tests"
KUBECONFIG="$sentinel" Y_CLUSTER_REQUIRE_GUEST_HELPER=1 go test -count=1 ./...
if [ "$sentinel_sum" != "$(sha256sum "$sentinel")" ]; then
  echo "FAIL: a unit test modified \$KUBECONFIG ($sentinel)" >&2
  exit 1
fi
rm "$sentinel"

echo
echo "==> go vet"
go vet ./...

echo
if command -v golangci-lint >/dev/null 2>&1; then
  echo "==> golangci-lint"
  golangci-lint run --timeout=5m
else
  echo "==> golangci-lint  (skipped: not installed; CI runs it)"
fi

echo
if command -v shellcheck >/dev/null 2>&1; then
  echo "==> shellcheck"
  shellcheck -x --severity=warning test.sh scripts/*.sh testdata/appliance-hooks/*.sh pkg/dockerhost/guest/*.sh
else
  echo "==> shellcheck  (skipped: not installed; CI runs it)"
fi

echo
echo "==> smoke test against built binary"
bin=$(mktemp -d)/y-cluster
trap 'rm -rf "$(dirname "$bin")"' EXIT
go build -o "$bin" ./cmd/y-cluster
Y_CLUSTER_BIN="$bin" bash scripts/e2e-binary-smoke.sh

# scripts/build-linux.sh is what `turbo run compile` and the image build run. Build one
# platform that runs here into a temporary directory, so cmd/y-cluster/target is left
# alone, once without VERSION (main.go's default) and once with it.
if [ "$(go env GOOS)" = linux ]; then
  echo
  echo "==> scripts/build-linux.sh version handling"
  build_dir=$(dirname "$bin")/build-linux
  platform="linux/$(go env GOARCH)"
  env -u VERSION TARGET_DIR="$build_dir" PLATFORMS="$platform" bash scripts/build-linux.sh
  out=$("$build_dir/$platform/y-cluster" --version)
  echo "$out"
  if ! grep -Eq ' version dev( |$)' <<<"$out"; then
    echo "FAIL: build-linux.sh without VERSION: expected version dev, got: $out" >&2
    exit 1
  fi
  VERSION=test-1 TARGET_DIR="$build_dir" PLATFORMS="$platform" bash scripts/build-linux.sh
  out=$("$build_dir/$platform/y-cluster" --version)
  echo "$out"
  if ! grep -Eq ' version test-1( |$)' <<<"$out"; then
    echo "FAIL: build-linux.sh with VERSION=test-1: expected version test-1, got: $out" >&2
    exit 1
  fi
fi

if command -v container >/dev/null 2>&1 && container system status >/dev/null 2>&1; then
  echo
  echo "==> e2e applecontainer (-tags=e2e,applecontainer)"
  # Their own tests only: the untagged e2e tests need Docker.
  ac_kubeconfig=$(mktemp)
  KUBECONFIG="$ac_kubeconfig" go test -tags e2e,applecontainer -count=1 -timeout=20m -run '^TestApplecontainer' ./e2e/
  rm "$ac_kubeconfig"
fi

if ! docker info >/dev/null 2>&1; then
  echo
  echo "Docker daemon not reachable; skipping e2e."
  exit 0
fi

tags="e2e,docker"
timeout=20m
if [ -e /dev/kvm ] && command -v qemu-system-x86_64 >/dev/null 2>&1; then
  tags+=",kvm"
  # Every qemu test provisions a VM: the set runs for about an hour
  # and writes several GB of disk images per test under TMPDIR. /tmp
  # is a RAM-backed tmpfs on most distros; /var/tmp is on disk.
  timeout=120m
  export TMPDIR="${TMPDIR:-/var/tmp}"
fi

echo
echo "==> e2e (-tags=$tags)"
# The provisioner tests write their contexts to $KUBECONFIG (the docker
# ones fail without it, the qemu ones skip); a throwaway file keeps the
# operator's contexts out of it.
e2e_tests_kubeconfig=$(mktemp)
KUBECONFIG="$e2e_tests_kubeconfig" go test -tags "$tags" -count=1 -timeout="$timeout" ./e2e/
rm "$e2e_tests_kubeconfig"

if [[ "$tags" == *kvm* ]]; then
  echo
  echo "==> appliance export/import round trip with hook fixture"
  # Unprivileged host ports and a throwaway kubeconfig, so the run
  # neither needs CAP_NET_BIND_SERVICE nor touches the operator's
  # contexts.
  e2e_kubeconfig=$(mktemp)
  KUBECONFIG="$e2e_kubeconfig" \
  NAME=appliance-hooks-e2e \
  APP_HTTP_PORT=39080 APP_HTTPS_PORT=39443 APP_API_PORT=39643 APP_SSH_PORT=2229 \
  APPLIANCE_SEED_CMD="$PWD/testdata/appliance-hooks/seed.sh" \
  APPLIANCE_VERIFY_CMD="$PWD/testdata/appliance-hooks/verify.sh" \
    bash scripts/e2e-appliance-export-import.sh
  rm "$e2e_kubeconfig"
fi

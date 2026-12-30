#!/bin/sh
# y-cluster dockerhost guest on Apple's container tool: what cloud-init, systemd
# and the setup script do in the qemu guest. Runs on every start, under docker-init
# as pid 1, and becomes dockerd. See DOCKERHOST.md in y-cluster.
set -eu

log() { echo "y-cluster-dockerhost-boot: $*"; }

# vmnet hands out another address on every start; clients and the server
# certificate use this one.
ip addr replace "$(cat /etc/y-cluster-dockerhost/address)/32" dev eth0
sysctl -q -p /etc/sysctl.d/90-y-cluster-dockerhost.conf
# As udev sets it elsewhere: rootless daemons in containers open it.
chmod 666 /dev/net/tun
/usr/local/sbin/y-cluster-dockerhost-egress

# The idle reaper counts the guest's age from here.
state=/var/lib/y-cluster-dockerhost
mkdir -p "$state"
[ -s "$state/created" ] || date +%s >"$state/created"
date +%s >"$state/lease"

keep() {
  while :; do
    "$@" || true
    log "$1 exited, starting it again"
    sleep 2
  done
}
plugin=/run/docker/plugins/y-cluster-remote-only.sock
keep /usr/local/sbin/y-cluster-dockerhost-remote-only "$plugin" &
keep buildkitd --config /etc/buildkit/buildkitd.toml &

(
  export Y_DOCKERHOST_POWEROFF="kill 1" Y_DOCKERHOST_CONSOLE=/dev/null
  sleep 240
  while sleep 60; do /usr/local/sbin/y-cluster-dockerhost-idle check || true; done
) &

# dockerd does not start without the plugin.
i=0
while [ ! -S "$plugin" ]; do
  i=$((i + 1))
  [ "$i" -le 100 ] || { log "no $plugin" >&2; exit 1; }
  sleep 0.1
done
exec dind dockerd

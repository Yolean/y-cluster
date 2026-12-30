#!/bin/sh
# y-cluster dockerhost idle reaper, inside the guest. See DOCKERHOST.md.
#
#   check    run every minute (y-cluster-dockerhost-idle.timer, or the
#            applecontainer guest's boot script): powers the guest off when
#            it has been idle for IDLE_TIMEOUT seconds, or when it is older
#            than MAX_AGE seconds and idle right now.
#   lease IDLE_TIMEOUT MAX_AGE
#            run by the host's `y-cluster dockerhost provision`: someone
#            wants the guest. Also sets the limits (0 = off).
#   status   prints busy or idle.
#
# Busy means an established TCP connection in the guest's own network
# namespace other than ssh and loopback: a docker or buildctl client, a
# pull or push under way. A client of a published port is not seen: its
# connection goes past this namespace into the container's. Running
# containers alone do not count, so a forgotten `docker run -d` does not
# keep the guest up forever. Powering off ends the VM on the host
# and frees its memory; the disk stays, and the next provision boots it
# again (or recreates it when it is older than the maximum age).
set -eu

# The overrides are for y-cluster's unit test of this script, and the last
# two for the applecontainer guest, which has no systemd and no console.
dir=${Y_DOCKERHOST_STATE_DIR:-/var/lib/y-cluster-dockerhost}
conf=${Y_DOCKERHOST_REAPER_CONF:-/etc/y-cluster-dockerhost/reaper.conf}
net=${Y_DOCKERHOST_PROC_NET:-/proc/net}
console=${Y_DOCKERHOST_CONSOLE:-/dev/console}
poweroff=${Y_DOCKERHOST_POWEROFF:-systemctl poweroff}
now=$(date +%s)

# /proc/net/tcp: local and remote address in hex, the bytes of each 32-bit
# word reversed, then the state. 01 is established, port 0016 is 22 and an
# address ending in 7F is 127.0.0.0/8. No tcp6 where IPv6 is off.
busy() {
  cat "$net/tcp" "$net/tcp6" 2>/dev/null | awk '
    $4 != "01" { next }
    $2 ~ /:0016$/ { next }
    $3 ~ /^(0000000000000000FFFF0000)?......7F:/ { next }
    $3 ~ /^00000000000000000000000001000000:/ { next }
    { n++ }
    END { exit (n > 0 ? 0 : 1) }'
}

# A missing or garbled file reads as 0.
num() {
  v=$(cat "$1" 2>/dev/null || true)
  case "$v" in
    '' | *[!0-9]*) echo 0 ;;
    *) echo "$v" ;;
  esac
}

case "${1:-check}" in
  lease)
    install -d -m 0755 "$dir"
    echo "$now" > "$dir/lease"
    if [ $# -ge 3 ]; then
      printf 'IDLE_TIMEOUT=%d\nMAX_AGE=%d\n' "$2" "$3" > "$conf"
    fi
    ;;
  status)
    if busy; then echo busy; else echo idle; fi
    ;;
  check)
    IDLE_TIMEOUT=0
    MAX_AGE=0
    # shellcheck source=/dev/null
    [ ! -r "$conf" ] || . "$conf"
    if busy; then
      echo "$now" > "$dir/last-active"
      exit 0
    fi
    created=$(num "$dir/created")
    # Not set up (yet): nothing to measure against.
    [ "$created" -gt 0 ] || exit 0
    last=$created
    for f in lease last-active; do
      v=$(num "$dir/$f")
      [ "$v" -le "$last" ] || last=$v
    done
    reason=""
    if [ "$MAX_AGE" -gt 0 ] && [ $((now - created)) -ge "$MAX_AGE" ]; then
      reason="older than the maximum age of ${MAX_AGE}s"
    elif [ "$IDLE_TIMEOUT" -gt 0 ] && [ $((now - last)) -ge "$IDLE_TIMEOUT" ]; then
      reason="idle for $((now - last))s"
    fi
    [ -n "$reason" ] || exit 0
    msg="y-cluster dockerhost: powering off, $reason"
    echo "$msg"
    # The host keeps the serial console in its console log.
    echo "$msg" > "$console" 2>/dev/null || true
    # shellcheck disable=SC2086 # a command line
    $poweroff
    ;;
  *)
    echo "usage: $0 check | status | lease IDLE_TIMEOUT MAX_AGE" >&2
    exit 2
    ;;
esac

#!/usr/bin/env bash
# e2e: Cilium's WireGuard strict mode on a cluster of two nodes.
#
# Provisions a two-node cluster with y-cluster (provider glesys,
# workers: 1: a control plane and a worker, Talos, Cilium with the
# manifest built into this checkout's y-cluster), runs the checks
# below, and tears the cluster down. With --context it runs the same
# checks against a cluster that exists and has two or more nodes, and
# removes only what it created there.
#
# Two nodes, because a single node sends no pod traffic to another
# node: WireGuard and strict mode have nothing to act on there.
# y-cluster's qemu, docker, multipass and applecontainer providers
# make one node, and hetzner runs flannel; glesys is the provider that
# makes more than one node with Cilium. CILIUM_WIREGUARD.md says more.
#
# Checks, each printed as PASS or FAIL with what it saw:
#   (a) every node's Cilium agent reports WireGuard, and its peers are
#       exactly the other nodes, by the public key each node publishes
#       (network.cilium.io/wg-pub-key) and by endpoint address.
#   (b) pod-to-pod traffic between the nodes is encrypted on the wire:
#       during a TCP echo of a random marker from a pod on node A to a
#       pod on node B, a capture on B's underlay interface of what
#       comes from or goes to A holds WireGuard (UDP 51871) packets,
#       no VXLAN (UDP 8472), no packet with either pod's address, and
#       not the marker.
#   (c) strict mode drops pod traffic that would leave or arrive
#       unencrypted, both directions, provoked deterministically:
#       egress: the pod on A sends to an address in the strict CIDR
#         that no node's pod CIDR holds, which is what a pod on a node
#         that A does not know yet looks like to A. Cilium has no
#         tunnel entry for it, so the kernel routes it out of A's own
#         interface. Strict egress must drop every packet there (A's
#         datapath counter "Traffic is unencrypted", egress, rises by
#         at least the number sent) and a capture on A's interface
#         must see none of them.
#       ingress: a privileged host-network pod on A writes VXLAN frames
#         straight onto A's interface (AF_PACKET with
#         PACKET_QDISC_BYPASS, so neither A's Cilium datapath nor
#         WireGuard sees them) to B's VXLAN port, carrying a UDP
#         datagram from the pod on A to the pod on B. This is
#         unencrypted pod traffic as a node that leaked it, or anyone
#         on the path, would deliver it. Strict ingress must drop it
#         in B's overlay program: B's counter "Traffic is unencrypted",
#         ingress, rises by at least the number sent, the capture on B
#         shows they arrived, and the pod on B never receives the
#         marker, while the same datagram sent the normal way (through
#         WireGuard) does arrive.
#       Both are reliable because they do not depend on timing: the
#       egress address has no ipcache entry for as long as the test
#       runs, and the overlay program drops every packet that lacks
#       the mark WireGuard decryption sets, whatever is inside.
#
# Prerequisites (provisioning mode): a GleSYS project and API key in
# GLESYS_PROJECT and GLESYS_API_KEY, the key allowing this host's
# public address; go (to build y-cluster from this checkout, or
# Y_CLUSTER); kubectl; bash, awk, od. The two servers bill until the
# teardown at the end; with KEEP_CLUSTER=1 they stay up and the
# script prints the teardown command.
#
# Exit codes: 0 every check passed; 1 a check failed; 2 a
# prerequisite, provision or setup step failed; 3 inconclusive (the
# injected frames did not reach node B, so strict ingress could not
# be judged).

[ -z "${DEBUG:-}" ] || set -x
set -eo pipefail

YHELP='e2e-wireguard-strict-two-node.sh - provision two nodes and check Cilium WireGuard strict mode

Usage:
  e2e-wireguard-strict-two-node.sh              provision (glesys, workers: 1), check, tear down
  e2e-wireguard-strict-two-node.sh --dry-run    write and validate the provision config, create nothing
  e2e-wireguard-strict-two-node.sh --context C  check an existing cluster of two or more nodes

Environment:
  GLESYS_PROJECT, GLESYS_API_KEY  GleSYS credentials (provisioning only)
  CONTEXT          context and server name (default: wgstrict-<random>)
  DATACENTER       GleSYS datacenter (default: the provider default)
  WORKER_MEMORY    worker memory in MB (default 4096)
  WORKER_CPUS      worker cores (default 2)
  API_ALLOWED_CIDRS  comma-separated CIDRs; turns the Talos firewall on (default: off)
  KEEP_CLUSTER     1: leave the cluster up after the checks
  Y_CLUSTER        y-cluster binary (default: built from this checkout)
  NETSHOOT_IMAGE   test image with tcpdump, socat, python3 and scapy
  WG_STRICT_ONE_NODE  1 with --context: run against one node, to try the
                   script itself; the cross-node checks are skipped and
                   the result is never a pass
  DEBUG            non-empty: bash trace

Exit codes: 0 pass, 1 a check failed, 2 setup failed, 3 inconclusive'

MODE=provision
CONTEXT="${CONTEXT:-}"
case "${1:-}" in
  help|--help|-h) echo "$YHELP"; exit 0 ;;
  --dry-run) MODE=dry-run ;;
  --context)
    MODE=existing
    CONTEXT="${2:-}"
    [ -n "$CONTEXT" ] || { echo "--context needs a context name" >&2; exit 2; }
    ;;
  "") ;;
  *) echo "unknown argument: $1 (see --help)" >&2; exit 2 ;;
esac

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
NETSHOOT_IMAGE="${NETSHOOT_IMAGE:-docker.io/nicolaka/netshoot:v0.15@sha256:47b907d662d139d1e2f22bfe14f4efca1e3f1feed283572f47c970c780c03b61}"
NS="wg-strict-e2e"
SENT=5           # packets per strict-mode probe
ECHO_LINES=50    # marker lines in the cross-node echo
ONE_NODE="${WG_STRICT_ONE_NODE:-}"
[ "$MODE" = existing ] || ONE_NODE=""

die() { echo "ERROR: $*" >&2; exit 2; }
log() { echo "==> $*"; }

FAILED=0
INCONCLUSIVE=0
pass() { echo "PASS $*"; }
fail() { echo "FAIL $*"; FAILED=1; }
skip() { echo "SKIP $*"; }

for c in kubectl awk od; do
  command -v "$c" >/dev/null || die "$c not on PATH"
done
if [ "$MODE" = provision ]; then
  [ -n "${GLESYS_PROJECT:-}" ] || die "GLESYS_PROJECT is unset"
  [ -n "${GLESYS_API_KEY:-}" ] || die "GLESYS_API_KEY is unset"
fi

WORK=$(mktemp -d "${TMPDIR:-/tmp}/wg-strict-e2e.XXXXXX")
log "work directory $WORK"

# ---------------------------------------------------------------------------
# Provisioning

ycluster() {
  if [ -z "${Y_CLUSTER:-}" ]; then
    command -v go >/dev/null || die "go not on PATH; build y-cluster or set Y_CLUSTER"
    log "building y-cluster from $REPO_ROOT"
    go -C "$REPO_ROOT" build -o "$WORK/y-cluster" ./cmd/y-cluster
    Y_CLUSTER="$WORK/y-cluster"
  fi
  "$Y_CLUSTER" --version
}

write_config() {
  CONTEXT="${CONTEXT:-wgstrict-$(od -An -N3 -tx1 /dev/urandom | tr -d ' \n')}"
  mkdir -p "$WORK/cluster"
  {
    echo "provider: glesys"
    echo "context: $CONTEXT"
    [ -z "${DATACENTER:-}" ] || echo "dataCenter: $DATACENTER"
    echo "workers: 1"
    echo "memory: \"${WORKER_MEMORY:-4096}\""
    echo "cpus: \"${WORKER_CPUS:-2}\""
    echo "cni: cilium"
    if [ -n "${API_ALLOWED_CIDRS:-}" ]; then
      echo "apiAllowedCIDRs:"
      tr ',' '\n' <<<"$API_ALLOWED_CIDRS" | awk 'NF { print "  - " $1 }'
    fi
  } > "$WORK/cluster/y-cluster-provision.yaml"
  log "config $WORK/cluster/y-cluster-provision.yaml"
  cat "$WORK/cluster/y-cluster-provision.yaml"
}

teardown() {
  local rc=$?
  if [ "${KEEP_CLUSTER:-}" = 1 ]; then
    log "KEEP_CLUSTER=1: the cluster stays up and bills; tear it down with:"
    echo "  KUBECONFIG=$KUBECONFIG $Y_CLUSTER teardown -c $WORK/cluster"
    exit "$rc"
  fi
  log "tearing down $CONTEXT"
  if KUBECONFIG="$KUBECONFIG" "$Y_CLUSTER" teardown -c "$WORK/cluster"; then
    log "teardown done"
    rm -rf "$WORK"
  else
    echo "ERROR: teardown failed; the servers may still bill. Retry:" >&2
    echo "  KUBECONFIG=$KUBECONFIG $Y_CLUSTER teardown -c $WORK/cluster" >&2
    [ "$rc" != 0 ] || rc=2
  fi
  exit "$rc"
}

case "$MODE" in
  dry-run)
    trap 'rm -rf "$WORK"' EXIT
    ycluster
    write_config
    # Provision validates the config before it reads the credentials;
    # without them it stops there, having created nothing.
    out=$(env -u GLESYS_PROJECT -u GLESYS_API_KEY KUBECONFIG="$WORK/kubeconfig" \
      "$Y_CLUSTER" provision -c "$WORK/cluster" 2>&1) && die "provision ran without credentials: $out"
    if grep -q 'GLESYS_PROJECT is unset' <<<"$out"; then
      log "dry run: the config passed validation; nothing was created"
      exit 0
    fi
    echo "$out" >&2
    die "the config did not pass validation"
    ;;
  provision)
    ycluster
    write_config
    # The cluster's context goes to a kubeconfig of its own, so the
    # operator's contexts are left alone.
    export KUBECONFIG="$WORK/kubeconfig"
    trap teardown EXIT
    log "provisioning $CONTEXT (two GleSYS servers; they bill until teardown)"
    "$Y_CLUSTER" provision -c "$WORK/cluster" || die "provision failed"
    ;;
  existing)
    trap 'kubectl --context="$CONTEXT" delete namespace "$NS" --wait=false >/dev/null 2>&1 || true; rm -rf "$WORK"' EXIT
    ;;
esac

# ---------------------------------------------------------------------------
# Checks

k() { kubectl --context="$CONTEXT" "$@"; }

# Ready nodes. A is preferably a node that is not a control plane.
mapfile -t NODES < <(k get nodes -o jsonpath='{range .items[*]}{.metadata.name} {.status.conditions[?(@.type=="Ready")].status} {.metadata.labels.node-role\.kubernetes\.io/control-plane}{"\n"}{end}' \
  | awk '$2 == "True" { print ($3 == "" ? 0 : 1) " " $1 }' | sort | awk '{ print $2 }')
if [ "${#NODES[@]}" -ge 2 ]; then
  NODE_A=${NODES[0]}; NODE_B=${NODES[1]}
elif [ "${#NODES[@]}" -eq 1 ] && [ "$ONE_NODE" = 1 ]; then
  NODE_A=${NODES[0]}; NODE_B=${NODES[0]}
  echo "WG_STRICT_ONE_NODE=1: one node, the cross-node checks are skipped; this run is not a pass"
else
  die "${#NODES[@]} Ready node(s) in context $CONTEXT; the checks need two"
fi

node_ipv4() {
  k get node "$1" -o jsonpath='{range .status.addresses[?(@.type=="InternalIP")]}{.address}{"\n"}{end}' \
    | grep -m1 -E '^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$'
}
IP_A=$(node_ipv4 "$NODE_A") || die "no IPv4 InternalIP on $NODE_A"
IP_B=$(node_ipv4 "$NODE_B") || die "no IPv4 InternalIP on $NODE_B"
log "node A $NODE_A $IP_A, node B $NODE_B $IP_B"

agent() {
  k -n kube-system get pods -l k8s-app=cilium --field-selector "spec.nodeName=$1" -o name | head -1
}
AGENT_A=$(agent "$NODE_A"); AGENT_B=$(agent "$NODE_B")
[ -n "$AGENT_A" ] && [ -n "$AGENT_B" ] || die "no Cilium agent pod on $NODE_A or $NODE_B"
dbg() { local a=$1; shift; k -n kube-system exec "$a" -c cilium-agent -- cilium-dbg "$@"; }

# The datapath's count of packets dropped as "Traffic is unencrypted"
# in one direction (ingress or egress), summed over the code locations.
unencrypted_drops() {
  dbg "$1" bpf metrics list -o jsonpath='{range [?(@.reason=="Traffic is unencrypted")]}{.direction} {.packets}{"\n"}{end}' \
    | awk -v d="$2" '$1 == d { n += $2 } END { print n + 0 }'
}

cfg() { k -n kube-system get configmap cilium-config -o jsonpath="{.data.$1}"; }
STRICT_CIDR=$(cfg encryption-strict-egress-cidr)
log "cilium-config: wireguard=$(cfg enable-wireguard) strict egress=$(cfg enable-encryption-strict-mode-egress) cidr=$STRICT_CIDR allowRemoteNodeIdentities=$(cfg encryption-strict-egress-allow-remote-node-identities) strict ingress=$(cfg enable-encryption-strict-mode-ingress) ipv4-native-routing-cidr=$(cfg ipv4-native-routing-cidr)"
[ -n "$STRICT_CIDR" ] || die "cilium-config has no encryption-strict-egress-cidr: strict egress is not configured"

log "starting test pods in namespace $NS ($NETSHOOT_IMAGE)"
pod() { # name node hostNetwork
  cat <<EOF
---
apiVersion: v1
kind: Pod
metadata:
  name: $1
  namespace: $NS
spec:
  nodeName: $2
  hostNetwork: $3
  terminationGracePeriodSeconds: 1
  tolerations:
  - operator: Exists
  containers:
EOF
  if [ "$3" = true ]; then
    cat <<EOF
  - name: main
    image: $NETSHOOT_IMAGE
    command: ["sleep", "infinity"]
    securityContext:
      privileged: true
EOF
  else
    cat <<EOF
  - name: main
    image: $NETSHOOT_IMAGE
    command: ["socat", "TCP-LISTEN:8080,fork,reuseaddr", "EXEC:cat"]
  - name: udp
    image: $NETSHOOT_IMAGE
    command: ["socat", "-u", "UDP-RECV:9999", "STDOUT"]
EOF
  fi
}
{
  cat <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: $NS
  labels:
    pod-security.kubernetes.io/enforce: privileged
EOF
  pod pod-a "$NODE_A" false
  pod pod-b "$NODE_B" false
  pod host-a "$NODE_A" true
  [ "$NODE_A" = "$NODE_B" ] || pod host-b "$NODE_B" true
} | k apply -f - >/dev/null || die "could not create the test pods"
HOST_B=host-b; [ "$NODE_A" != "$NODE_B" ] || HOST_B=host-a
k -n "$NS" wait --for=condition=Ready pod --all --timeout=600s >/dev/null || die "test pods not Ready"
POD_A=$(k -n "$NS" get pod pod-a -o jsonpath='{.status.podIP}')
POD_B=$(k -n "$NS" get pod pod-b -o jsonpath='{.status.podIP}')
log "pod-a $POD_A on $NODE_A, pod-b $POD_B on $NODE_B"

# The underlay interface: the one that holds the node's address.
underlay() {
  k -n "$NS" exec "$1" -- ip -o -4 addr show | awk -v ip="$2" '{ split($4, a, "/") } a[1] == ip { print $2; exit }'
}
DEV_A=$(underlay host-a "$IP_A"); DEV_B=$(underlay "$HOST_B" "$IP_B")
[ -n "$DEV_A" ] && [ -n "$DEV_B" ] || die "no interface holds the node address"
log "underlay interfaces: $NODE_A $DEV_A, $NODE_B $DEV_B"

# capture_start POD DEV NAME FILTER / capture_stop POD NAME
capture_start() {
  k -n "$NS" exec "$1" -- sh -c "rm -f /tmp/$3.pcap /tmp/$3.err; (tcpdump -i $2 -nn -U -w /tmp/$3.pcap '$4' >/tmp/$3.err 2>&1 &)"
  for _ in $(seq 1 20); do
    k -n "$NS" exec "$1" -- grep -q listening "/tmp/$3.err" 2>/dev/null && return 0
    sleep 0.5
  done
  die "tcpdump did not start in $1: $(k -n "$NS" exec "$1" -- cat "/tmp/$3.err")"
}
capture_stop() {
  sleep 2
  k -n "$NS" exec "$1" -- sh -c 'pkill tcpdump; sleep 1'
}
# capture_count POD NAME [FILTER]: packets in the capture that match
capture_count() {
  k -n "$NS" exec "$1" -- sh -c "tcpdump -nn -r /tmp/$2.pcap '${3:-}' 2>/dev/null | wc -l" | tr -d ' '
}
# capture_has POD NAME TEXT: occurrences of TEXT in the captured payloads
capture_has() {
  k -n "$NS" exec "$1" -- sh -c "tcpdump -nn -A -r /tmp/$2.pcap 2>/dev/null | grep -c '$3' || true" | tr -d ' '
}

marker() { echo "wgstrict-$1-$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')"; }

# --- (a) -------------------------------------------------------------------
log "(a) WireGuard peers"
mapfile -t ALL_NODES < <(k get nodes -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
for n in "${ALL_NODES[@]}"; do
  a=$(agent "$n")
  [ -n "$a" ] || { fail "(a) $n: no Cilium agent"; continue; }
  mode=$(dbg "$a" status -o jsonpath='{.encryption.mode}')
  peers=$(dbg "$a" status -o jsonpath='{range .encryption.wireguard.interfaces[*].peers[*]}{.public-key} {.endpoint}{"\n"}{end}' | sort)
  want=$(for o in "${ALL_NODES[@]}"; do
    [ "$o" != "$n" ] || continue
    echo "$(k get ciliumnode "$o" -o jsonpath='{.metadata.annotations.network\.cilium\.io/wg-pub-key}') $(node_ipv4 "$o"):51871"
  done | sort)
  if [ "$mode" = Wireguard ] && [ "$peers" = "$want" ]; then
    pass "(a) $n: encryption $mode, peers $(echo "$peers" | grep -c . || true) = every other node by key and endpoint"
  else
    fail "(a) $n: encryption '$mode', peers:"$'\n'"${peers:-  (none)}"$'\n'"  want:"$'\n'"${want:-  (none)}"
  fi
done

# --- (b) -------------------------------------------------------------------
log "(b) pod-to-pod traffic between the nodes, on B's wire"
M=$(marker echo)
if [ "$NODE_A" = "$NODE_B" ]; then
  skip "(b) needs two nodes"
else
  capture_start "$HOST_B" "$DEV_B" b "host $IP_A"
  echoed=$(k -n "$NS" exec pod-a -c main -- sh -c "for i in \$(seq 1 $ECHO_LINES); do echo $M; done | socat -t3 - TCP:$POD_B:8080" | grep -c "$M" || true)
  capture_stop "$HOST_B"
  total=$(capture_count "$HOST_B" b)
  wg=$(capture_count "$HOST_B" b "udp port 51871")
  vxlan=$(capture_count "$HOST_B" b "udp port 8472")
  pods=$(capture_count "$HOST_B" b "host $POD_A or host $POD_B")
  plain=$(capture_has "$HOST_B" b "$M")
  detail="echoed $echoed/$ECHO_LINES; on $DEV_B to/from $IP_A: $total packets, wireguard $wg, vxlan $vxlan, with a pod address $pods, with the marker $plain"
  if [ "$echoed" = "$ECHO_LINES" ] && [ "$wg" -gt 0 ] && [ "$vxlan" = 0 ] && [ "$pods" = 0 ] && [ "$plain" = 0 ]; then
    pass "(b) $detail"
  else
    fail "(b) $detail"
  fi
fi

# --- (c) egress ------------------------------------------------------------
log "(c) strict egress: pod-a to an address in $STRICT_CIDR that no node owns"
ip2int() { local IFS=.; read -r a b c d <<<"$1"; echo $(( (a << 24) | (b << 16) | (c << 8) | d )); }
int2ip() { echo "$(( ($1 >> 24) & 255 )).$(( ($1 >> 16) & 255 )).$(( ($1 >> 8) & 255 )).$(( $1 & 255 ))"; }
in_cidr() { # ip cidr
  local net=${2%/*} bits=${2#*/} mask
  mask=$(( bits == 0 ? 0 : (0xffffffff << (32 - bits)) & 0xffffffff ))
  [ $(( $(ip2int "$1") & mask )) = $(( $(ip2int "$net") & mask )) ]
}
strict_bits=${STRICT_CIDR#*/}
PROBE=$(int2ip "$(( ($(ip2int "${STRICT_CIDR%/*}") | ((1 << (32 - strict_bits)) - 1)) - 1 ))")
for c in $(k get nodes -o jsonpath='{range .items[*]}{range .spec.podCIDRs[*]}{@}{"\n"}{end}{end}' | grep -v :); do
  ! in_cidr "$PROBE" "$c" || die "the probe address $PROBE is in a node's pod CIDR $c; this script picks the last address of the strict CIDR"
done
M=$(marker egress)
before=$(unencrypted_drops "$AGENT_A" egress)
capture_start host-a "$DEV_A" egress "host $PROBE"
k -n "$NS" exec pod-a -c main -- sh -c "for i in \$(seq 1 $SENT); do echo $M | socat -u - UDP:$PROBE:9999; done" || true
capture_stop host-a
after=$(unencrypted_drops "$AGENT_A" egress)
seen=$(capture_count host-a egress)
detail="sent $SENT to $PROBE; $NODE_A dropped unencrypted egress $before -> $after; on $DEV_A: $seen packets to $PROBE"
if [ $(( after - before )) -ge "$SENT" ] && [ "$seen" = 0 ]; then
  pass "(c) egress: $detail"
else
  fail "(c) egress: $detail"
fi

# --- (c) ingress -----------------------------------------------------------
log "(c) strict ingress: plaintext VXLAN from $NODE_A's wire to $NODE_B for pod-b"
M_CONTROL=$(marker control)
k -n "$NS" exec pod-a -c main -- sh -c "echo $M_CONTROL | socat -u - UDP:$POD_B:9999"
sleep 2
if k -n "$NS" logs pod-b -c udp | grep -q "$M_CONTROL"; then
  pass "(c) ingress control: a datagram sent the normal way reaches pod-b"
else
  fail "(c) ingress control: a datagram sent the normal way did not reach pod-b, so the probe below proves nothing"
fi
VNI=$(k -n "$NS" get ciliumendpoint pod-a -o jsonpath='{.status.identity.id}')
M=$(marker ingress)
INJECT='
import socket, sys
from scapy.all import Ether, IP, UDP, VXLAN, Raw, raw
mode, dev, dst_mac, node_a, node_b, vni, pod_a, pod_b, marker, n = sys.argv[1:]
inner = (Ether(src="02:00:00:00:00:01", dst="02:00:00:00:00:02")
         / IP(src=pod_a, dst=pod_b) / UDP(sport=40000, dport=9999) / Raw(marker.encode()))
vxlan = VXLAN(vni=int(vni), flags=0x08) / inner
if mode == "wire":
    src_mac = open("/sys/class/net/%s/address" % dev).read().strip()
    frame = raw(Ether(src=src_mac, dst=dst_mac) / IP(src=node_a, dst=node_b)
                / UDP(sport=45678, dport=8472) / vxlan)
    s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW)
    s.setsockopt(263, 20, 1)  # SOL_PACKET, PACKET_QDISC_BYPASS: skip tc egress
    s.bind((dev, 0))
    for _ in range(int(n)):
        s.send(frame)
else:  # one node: through the local stack into the node own VXLAN socket
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    for _ in range(int(n)):
        s.sendto(raw(vxlan), (node_b, 8472))
print("sent %s VXLAN frames %s -> %s:8472 vni %s, inner %s -> %s:9999" % (n, node_a, node_b, vni, pod_a, pod_b))
'
if [ "$NODE_A" = "$NODE_B" ]; then
  inject_mode=local; DST_MAC=none
else
  inject_mode=wire
  # The next hop towards B on A's interface, and its MAC.
  nh=$(k -n "$NS" exec host-a -- ip route get "$IP_B" | awk '{ for (i = 1; i < NF; i++) if ($i == "via") { print $(i+1); exit } }')
  nh=${nh:-$IP_B}
  k -n "$NS" exec host-a -- ping -c1 -W2 "$nh" >/dev/null 2>&1 || true
  DST_MAC=$(k -n "$NS" exec host-a -- ip neigh show "$nh" dev "$DEV_A" | awk '{ for (i = 1; i < NF; i++) if ($i == "lladdr") print $(i+1) }' | head -1)
  [ -n "$DST_MAC" ] || die "no MAC for next hop $nh on $NODE_A"
fi
before=$(unencrypted_drops "$AGENT_B" ingress)
capture_start "$HOST_B" "$DEV_B" ingress "udp dst port 8472"
k -n "$NS" exec host-a -- python3 -c "$INJECT" "$inject_mode" "$DEV_A" "$DST_MAC" "$IP_A" "$IP_B" "${VNI:-2}" "$POD_A" "$POD_B" "$M" "$SENT" \
  || die "injecting the frames failed"
capture_stop "$HOST_B"
sleep 1
after=$(unencrypted_drops "$AGENT_B" ingress)
arrived=$(capture_count "$HOST_B" ingress)
delivered=$(k -n "$NS" logs pod-b -c udp | grep -c "$M" || true)
detail="sent $SENT; captured on $NODE_B $DEV_B: $arrived; $NODE_B dropped unencrypted ingress $before -> $after; pod-b received the marker $delivered times"
if [ "$inject_mode" = wire ] && [ "$arrived" = 0 ]; then
  echo "INCONCLUSIVE (c) ingress: $detail; the network between the nodes did not deliver UDP 8472, so strict ingress was not exercised"
  INCONCLUSIVE=1
elif [ $(( after - before )) -ge "$SENT" ] && [ "$delivered" = 0 ]; then
  pass "(c) ingress: $detail"
else
  fail "(c) ingress: $detail"
fi

echo
if [ "$FAILED" = 1 ]; then
  echo "RESULT: FAIL"; exit 1
elif [ "$INCONCLUSIVE" = 1 ]; then
  echo "RESULT: INCONCLUSIVE"; exit 3
elif [ "$NODE_A" = "$NODE_B" ]; then
  echo "RESULT: SELF-TEST ON ONE NODE, NOT A PASS (WG_STRICT_ONE_NODE=1)"; exit 1
fi
echo "RESULT: PASS"

# Cilium: WireGuard between nodes, in strict mode

Where y-cluster installs Cilium, pod traffic between nodes is encrypted with WireGuard, and
Cilium runs WireGuard in strict mode: pod traffic between nodes that would leave a node or
reach a pod unencrypted is dropped instead. This page says what that covers, what it does not,
and how to test it on two nodes.

Cilium is the CNI on:

- `qemu` and `host` (k3s): `cilium-k3s.yaml`, applied by `provision` and `platform install`;
- `glesys` (Talos) with `cni: cilium`, the default: `cilium-talos.yaml`, applied by `provision`.

`docker`, `multipass`, `applecontainer` and `hetzner` run k3s's flannel, and glesys with
`cni: flannel` runs Talos's: no encryption and no strict mode there. The manifests are
rendered from the Cilium chart by `pkg/provision/cilium/render.sh`, which lists every value.

## A single node is not protection

WireGuard encrypts traffic between nodes. On a cluster of one node (every qemu and host
cluster, and glesys with `workers: 0`) pod traffic never goes to another node, so there is
nothing for WireGuard to encrypt and nothing for strict mode to drop: the agents report
`Number of peers: 0`. Strict mode on one node only stops pod traffic to pod-network addresses
that no node owns from leaving the node. Traffic into the cluster (the gateway) and out of it
(to the internet) is not WireGuard traffic on any number of nodes; TLS is what protects it.

## What strict mode does

The settings, in each variant's `cilium-config` ConfigMap:

```
enable-wireguard: "true"
encrypt-node: "true"
enable-encryption-strict-mode-egress: "true"
encryption-strict-egress-cidr: "<pod CIDR>"
encryption-strict-egress-allow-remote-node-identities: "true"
enable-encryption-strict-mode-ingress: "true"
ipv4-native-routing-cidr: <pod CIDR>
```

**Egress.** A packet from an address in the pod CIDR to an address in the pod CIDR that is
about to leave a node outside the WireGuard tunnel is dropped. With tunnel routing, which
y-cluster keeps, a node encapsulates and so encrypts everything for the pod CIDR of every node
it knows. What remains is a destination in no known node's pod CIDR, such as a pod on a node
whose details have not reached this node yet; the kernel routes that out of the node's own
interface, and strict egress drops it there.

`ipv4-native-routing-cidr` is set to the same pod CIDR so that such a packet keeps its pod
source address. Without it, Cilium's iptables masquerading rewrites the source to the node's
address first, the strict check no longer sees pod traffic, and the payload leaves the node in
the clear. That was observed on a k3s node with strict mode on and this setting off: a pod's
UDP datagram to an unowned pod-network address went out of the node's interface, source
rewritten to the node, payload readable; with the setting on, the datapath dropped it
("Traffic is unencrypted"). With tunnel routing the setting changes only what is excluded
from masquerading: traffic for the tunnel never went through masquerading.

**Ingress.** Pod traffic that arrives at a node for a local pod without having come through
WireGuard is dropped: a VXLAN packet that was not decrypted first is dropped by the overlay
program, whatever it carries.

**The pod CIDR.** Strict egress covers one IPv4 CIDR: 10.42.0.0/16 for k3s (its default
`cluster-cidr`) and 10.244.0.0/16 for Talos (its default, which the glesys provisioner keeps).
`k3s.serverConfig` refuses `cluster-cidr`, and the Cilium install refuses a cluster whose nodes
have an IPv4 pod CIDR outside the variant's CIDR, before it applies anything: a k3s host that
other tooling set up with another `cluster-cidr` fails `platform install` with the nodes and
CIDRs named. IPv6 pod traffic is not covered by strict mode; a node with an IPv6 pod CIDR is
logged as such.

## The allowRemoteNodeIdentities trade-off

`encryption-strict-egress-allow-remote-node-identities` lets a packet within the pod CIDR
leave unencrypted when its destination is an address Cilium knows as another node's. Cilium
requires it with tunnel routing (the agent's flag: "This is required when tunneling is used";
its encryption docs: "This allows unencrypted traffic sent from or to an IP address associated
with a node identity"): each node's `cilium_host` address lies in the pod CIDR.

What it lets through is node traffic, never pod-to-pod traffic. Node traffic is encrypted by
node encryption (`encrypt-node`), except to and from control-plane nodes: Cilium opts those
out (label `node-role.kubernetes.io/control-plane`) so that every node can always reach the
apiserver to publish a new WireGuard key. A k3s server and a Talos control plane carry that
label, so traffic to and from their node addresses (the apiserver, the kubelet, host-network
pods there) is neither encrypted by WireGuard nor covered by strict mode; it relies on TLS.
Pod-to-pod traffic to and from a control-plane node is encrypted like any other.

## Existing clusters

The Cilium DaemonSet has no checksum of its ConfigMap, so applying a new manifest to a running
cluster (`y-cluster platform install`) changes the ConfigMap but not the running agents: they
read strict mode, and the native routing CIDR, only when they start. Restart them once after
the apply:

```
kubectl --context=<ctx> -n kube-system rollout restart daemonset/cilium
kubectl --context=<ctx> -n kube-system rollout status daemonset/cilium
kubectl --context=<ctx> -n kube-system exec ds/cilium -c cilium-agent -- cilium-dbg config --all | grep -i strict
```

The last command shows what a running agent uses (`EnableEncryptionStrictModeEgress : true`
and so on). Until the restart a cluster runs WireGuard as before, without strict mode.

## Checking a cluster

```
kubectl -n kube-system exec ds/cilium -c cilium-agent -- cilium-dbg encrypt status
kubectl -n kube-system exec <cilium pod on a node> -c cilium-agent -- cilium-dbg bpf metrics list
```

The first shows `Encryption: Wireguard` and the number of peers, which is the number of other
nodes. The second counts dropped packets by reason: `Traffic is unencrypted` in the `EGRESS`
direction (from `bpf_host.c`) is strict egress at work, in `INGRESS` (from `bpf_overlay.c`)
strict ingress.

## The two-node test

`scripts/e2e-wireguard-strict-two-node.sh` provisions a cluster of two nodes with y-cluster,
checks WireGuard and strict mode across them, and tears the cluster down. The checks, and why
each provocation is reliable, are in the script's header. In short:

- (a) every node's agent reports WireGuard with exactly the other nodes as peers, by the
  public key each publishes and by endpoint;
- (b) a TCP echo of a random marker from a pod on node A to a pod on node B shows, in a
  capture on B's own interface, WireGuard packets (UDP 51871) and no VXLAN, no pod address
  and no marker;
- (c) egress: the pod on A sends to a pod-network address no node owns; A's datapath drops
  every packet as unencrypted and none appears on A's interface. Ingress: plaintext VXLAN
  frames written straight onto A's interface (past A's Cilium and WireGuard) carry a datagram
  for the pod on B; B drops them as unencrypted and the pod never gets it, while the same
  datagram sent the normal way does arrive.

### Where it runs

Two nodes with Cilium are what y-cluster's glesys provider makes with `workers: 1` (a control
plane and a worker). The other providers make one node, or run flannel. So the test needs:

- a GleSYS project and an API key for it, in `GLESYS_PROJECT` and `GLESYS_API_KEY`; the key
  must list the public address of the machine that runs the test as an allowed host;
- that machine: Linux or macOS with bash, `kubectl`, `awk`, `od`, and Go (the script builds
  y-cluster from the checkout, so it tests the branch's manifests; `Y_CLUSTER` names a binary
  instead). It runs nothing heavy itself: 1 CPU and 2 GB of memory for the Go build are
  plenty. It needs outbound HTTPS to the GleSYS API and to the servers' public addresses on
  6443 and 50000;
- the two servers bill from provision until teardown: a control plane of 2 cores and 4096 MB
  and a worker of `WORKER_CPUS` (2) and `WORKER_MEMORY` (4096 MB), with 30 GB disks.

### Running it

From the repository root:

```
export GLESYS_PROJECT=... GLESYS_API_KEY=...   # e.g. source an env file kept outside the repo
scripts/e2e-wireguard-strict-two-node.sh 2>&1 | tee wg-strict-e2e.log
```

`--dry-run` first writes and validates the provision config without credentials and creates
nothing. `--context <ctx>` runs the checks against an existing cluster of two or more nodes
with y-cluster's Cilium (a glesys cluster with `workers` of 1 or more) and only removes its own
namespace. `CONTEXT`, `DATACENTER`, `API_ALLOWED_CIDRS` (turns the Talos firewall on, which
the test should pass with too) and `KEEP_CLUSTER=1` are in `--help`.

### Expected output

A pass ends like this (addresses, names, keys and counts vary; the counters are cumulative
since the agent started):

```
==> (a) WireGuard peers
PASS (a) <control plane>: encryption Wireguard, peers 1 = every other node by key and endpoint
PASS (a) <worker>: encryption Wireguard, peers 1 = every other node by key and endpoint
==> (b) pod-to-pod traffic between the nodes, on B's wire
PASS (b) echoed 50/50; on eth0 to/from <A>: 212 packets, wireguard 180, vxlan 0, with a pod address 0, with the marker 0
==> (c) strict egress: pod-a to an address in 10.244.0.0/16 that no node owns
PASS (c) egress: sent 5 to 10.244.255.254; <worker> dropped unencrypted egress 0 -> 10; on eth0: 0 packets to 10.244.255.254
==> (c) strict ingress: plaintext VXLAN from <worker>'s wire to <control plane> for pod-b
PASS (c) ingress control: a datagram sent the normal way reaches pod-b
sent 5 VXLAN frames <A> -> <B>:8472 vni <identity>, inner <pod-a> -> <pod-b>:9999
PASS (c) ingress: sent 5; captured on <control plane> eth0: 5; <control plane> dropped unencrypted ingress 0 -> 5; pod-b received the marker 0 times

RESULT: PASS
==> tearing down wgstrict-<random>
==> teardown done
```

and exits 0. Each socat send in the egress probe is two datagrams (the payload and an empty
one), so that counter rises by twice the number sent.

A failure prints `FAIL` on the check with what it saw, `RESULT: FAIL`, and exits 1, after the
teardown. What a failure means:

- (a) peers missing or wrong: WireGuard is not set up between the nodes (keys not
  exchanged, the agent not running with encryption);
- (b) `vxlan` or `with a pod address` above 0, or the marker found: pod traffic crossed the
  wire in the clear; `wireguard 0`: nothing went through WireGuard; `echoed` short: the pods
  could not talk at all, which is a connectivity failure, not an encryption one;
- (c) egress with packets on the wire: strict egress let pod traffic out unencrypted (for
  example the agents run without `ipv4-native-routing-cidr`, or were not restarted after an
  upgrade); with the counter not rising and nothing on the wire, something else dropped it;
- (c) ingress with the marker received: strict ingress let unencrypted pod traffic in.

`RESULT: INCONCLUSIVE` and exit 3 mean the injected VXLAN frames never reached node B (the
capture there saw none): the network between the servers filtered them, so strict ingress was
not exercised. Exit 2 is a setup error (missing credentials, provision failed, pods not
Ready); the teardown still runs.

### Teardown

The script tears the cluster down on every exit, pass, fail or error, and removes its work
directory when that succeeded. If the teardown fails it prints the command to retry, with the
work directory that holds the config and kubeconfig:

```
KUBECONFIG=<work>/kubeconfig <work>/y-cluster teardown -c <work>/cluster
```

`y-cluster teardown` destroys both servers and releases their addresses; the state it needs
is in `~/.cache/y-cluster-glesys/<context>-*`. With `KEEP_CLUSTER=1` the script prints the
same command instead of running it.

### Trying the script on one node

`WG_STRICT_ONE_NODE=1 scripts/e2e-wireguard-strict-two-node.sh --context <ctx>` runs it against
a cluster of one node, a qemu cluster for example, to try the script itself: (b) is skipped,
the ingress frames go to the node's own VXLAN port through its local stack instead of the
wire, and the result is never a pass.

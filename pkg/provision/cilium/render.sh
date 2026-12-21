#!/usr/bin/env bash
# render.sh -- regenerate the Cilium install manifests the provisioners
# apply to a cluster started without a CNI: cilium-talos.yaml (glesys,
# Talos) and cilium-k3s.yaml (qemu, k3s with --flannel-backend=none).
#
# Rendered ahead of time and embedded so the y-cluster binary needs no
# helm at provision time and every cluster gets the same manifest. Bump
# VERSION, run this with ystack's bin on PATH (y-helm pins helm), commit
# the result. Cilium publishes no static install manifest, only the
# chart, which is why this is rendered here instead of downloaded per
# version like Envoy Gateway's and cert-manager's release manifests.
#
# Shared values: WireGuard encryption of pod traffic between nodes and
# of the nodes' own traffic (encryption.nodeEncryption), kube-proxy
# kept, IPAM from the node's podCIDR. Hubble's TLS comes from the
# chart's cronJob generator, so every cluster creates its own CA at
# install time and the manifests carry no key material (helm's default
# generates one at render time, which would be committed and shared).
#
# WireGuard strict mode, both directions, so pod traffic between nodes
# is dropped rather than sent or delivered unencrypted:
#   - egress: a packet from the pod CIDR to the pod CIDR that leaves
#     the node outside the WireGuard tunnel is dropped. In tunnel
#     routing a node encapsulates, and so encrypts, everything for the
#     pod CIDR of every node it knows; what is left is a destination in
#     no known node's pod CIDR, such as a pod on a node whose
#     CiliumNode has not reached this one yet. The kernel routes that
#     out of the node's own interface, where it would leave in the
#     clear. The CIDR is each distribution's pod network, passed to
#     render below; it must follow the cluster's pod CIDR or pods
#     outside it are not covered.
#   - ipv4NativeRoutingCIDR, set to the same pod CIDR, takes the pod
#     CIDR out of Cilium's iptables masquerading. Without it the
#     packet above is masqueraded to the node's address before it
#     reaches the strict check, which then lets it out unencrypted
#     because its source is no longer a pod (seen on k3s: a pod's UDP
#     payload to an unowned pod address left the node in the clear).
#     In tunnel routing the setting changes only that exclusion: what
#     goes to the tunnel never left through masquerading.
#   - egress.allowRemoteNodeIdentities: lets through what Cilium knows
#     as a remote node, which the chart and Cilium's encryption docs
#     require in tunnel routing (the chart's default, kept here): each
#     node's cilium_host address lies in the pod CIDR and is reached
#     through the tunnel. Control-plane nodes are also remote nodes,
#     and Cilium opts them out of node encryption so that a node can
#     always reach the apiserver to publish a new WireGuard key.
#     Pod-to-pod traffic is not node traffic and stays strict.
#   - ingress: unencrypted pod traffic arriving from another node for a
#     local pod is dropped. Node-to-node traffic is not covered by
#     strict mode either way, only encrypted by nodeEncryption.
# Strict egress covers IPv4 only; both distributions run IPv4 pods.
set -euo pipefail
cd "$(dirname "$0")"
VERSION=1.20.2
HELM="${HELM:-y-helm}"
command -v "$HELM" >/dev/null || { echo "render.sh: $HELM not on PATH (put ystack's bin on PATH, or set HELM)" >&2; exit 1; }
"$HELM" repo add cilium https://helm.cilium.io/ >/dev/null 2>&1 || true
"$HELM" repo update cilium >/dev/null

# render OUT POD_CIDR [helm args...]
render() {
  local out=$1 podCIDR=$2; shift 2
  "$HELM" template cilium cilium/cilium --version "$VERSION" --namespace kube-system \
    --set ipam.mode=kubernetes \
    --set kubeProxyReplacement=false \
    --set encryption.enabled=true \
    --set encryption.type=wireguard \
    --set encryption.nodeEncryption=true \
    --set encryption.strictMode.egress.enabled=true \
    --set encryption.strictMode.egress.cidr="$podCIDR" \
    --set encryption.strictMode.egress.allowRemoteNodeIdentities=true \
    --set encryption.strictMode.ingress.enabled=true \
    --set ipv4NativeRoutingCIDR="$podCIDR" \
    --set hubble.tls.auto.method=cronJob \
    "$@" > "$out"
  if grep -q '^kind: Secret' "$out"; then
    echo "render.sh: $out contains a Secret; key material must not be committed" >&2
    exit 1
  fi
  echo "wrote $out for chart $VERSION"
}

# Talos's documented Cilium install with kube-proxy kept
# (docs.siderolabs.com/kubernetes-guides/cni/deploying-cilium): no
# SYS_MODULE (Talos loads no modules), cgroup v2 already mounted. The
# pod CIDR is Talos's default, which pkg/provision/glesys keeps
# (constants.DefaultIPv4PodCIDR, also in its firewall rules).
render cilium-talos.yaml 10.244.0.0/16 \
  --set 'securityContext.capabilities.ciliumAgent={CHOWN,KILL,NET_ADMIN,NET_RAW,IPC_LOCK,SYS_ADMIN,SYS_RESOURCE,DAC_OVERRIDE,FOWNER,SETGID,SETUID}' \
  --set 'securityContext.capabilities.cleanCiliumState={NET_ADMIN,SYS_ADMIN,SYS_RESOURCE}' \
  --set cgroup.autoMount.enabled=false \
  --set cgroup.hostRoot=/sys/fs/cgroup

# k3s with --flannel-backend=none writes no CNI section into its
# containerd config, so containerd uses its defaults, /etc/cni/net.d and
# /opt/cni/bin, which are also the chart's (checked on k3s 1.37).
# portmap chaining keeps hostPort working without kube-proxy
# replacement, which is how k3s ServiceLB publishes Envoy Gateway's
# 80/443 on the node; the provisioner links k3s's own portmap plugin
# into /opt/cni/bin. Default capabilities keep SYS_MODULE so the agent
# can load wireguard on Ubuntu. defaultLBServiceIPAM=none leaves
# LoadBalancer Services to k3s ServiceLB; Cilium's LB-IPAM would
# otherwise claim them too. One operator replica: the qemu provisioner
# is a single node, and the second replica of the default two stays
# Pending on its anti-affinity. The pod CIDR is k3s's default
# cluster-cidr, which y-cluster does not set and k3s.serverConfig
# cannot change (pkg/provision/k3s requiredSettings).
render cilium-k3s.yaml 10.42.0.0/16 \
  --set operator.replicas=1 \
  --set defaultLBServiceIPAM=none \
  --set cni.chainingMode=portmap

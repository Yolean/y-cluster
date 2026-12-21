// Package cilium installs Cilium as the CNI of a cluster started without
// one: Talos nodes generated with no CNI (glesys), and k3s started with
// --flannel-backend=none (qemu). The manifests are rendered from the
// upstream Helm chart by render.sh and embedded, so provisioning needs
// no helm and every cluster gets the same manifest; the values are in
// render.sh. Cilium is here for what flannel cannot do: encrypt pod
// traffic between nodes (WireGuard) and enforce NetworkPolicy.
// WireGuard runs in strict mode: pod traffic between nodes that is not
// encrypted is dropped, leaving and arriving, instead of sent in the
// clear. Strict egress covers one IPv4 CIDR per variant, the pod
// network of its distribution (render.sh, StrictEgressCIDR), so a
// cluster must keep its pods there: Talos's default, which the glesys
// provisioner keeps, and k3s's default cluster-cidr, which
// pkg/provision/k3s does not let k3s.serverConfig change. Install
// refuses a cluster whose nodes have pod CIDRs outside it, which is
// how a k3s host that other tooling set up with another cluster-cidr
// is caught.
package cilium

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"go.uber.org/zap"
)

// Variant selects the manifest rendered for a node distribution.
type Variant string

const (
	// Talos nodes: no module loading, cgroup v2 mounted by the OS.
	Talos Variant = "talos"
	// K3s nodes: portmap chaining for the hostPorts of k3s ServiceLB,
	// see K3sPortmapCommand.
	K3s Variant = "k3s"
)

//go:embed cilium-talos.yaml
var talosManifest []byte

//go:embed cilium-k3s.yaml
var k3sManifest []byte

// K3sPortmapCommand makes k3s's bundled portmap plugin available where
// containerd looks for CNI plugins once k3s runs without flannel
// (/opt/cni/bin, containerd's default). The target is k3s's own
// per-plugin symlink, which k3s repoints on upgrade; the plugin is a
// multi-call binary that dispatches on the name it is run as. The link
// may be made before k3s has unpacked its data dir. It runs as root:
// a k3s node bundle lists it as a post-install command.
const K3sPortmapCommand = "mkdir -p /opt/cni/bin && ln -sfn /var/lib/rancher/k3s/data/cni/portmap /opt/cni/bin/portmap"

// Manifest returns the embedded manifest of a variant.
func Manifest(v Variant) ([]byte, error) {
	switch v {
	case Talos:
		return talosManifest, nil
	case K3s:
		return k3sManifest, nil
	default:
		return nil, fmt.Errorf("no cilium manifest for variant %q", v)
	}
}

// Version is the chart (and Cilium) version the manifests were rendered
// from, read off one of them so it cannot drift from render.sh.
var Version = func() string {
	m := regexp.MustCompile(`quay\.io/cilium/cilium:v([0-9.]+)`).FindSubmatch(k3sManifest)
	if m == nil {
		return "unknown"
	}
	return string(m[1])
}()

// strictEgressCIDR matches the cilium-config key render.sh sets from
// each variant's pod CIDR.
var strictEgressCIDR = regexp.MustCompile(`(?m)^  encryption-strict-egress-cidr: "([^"]+)"$`)

// StrictEgressCIDR is the IPv4 CIDR a variant's manifest enforces
// WireGuard strict egress for: the pod network of its distribution.
// Read off the manifest so it cannot drift from render.sh.
func StrictEgressCIDR(v Variant) (netip.Prefix, error) {
	m, err := Manifest(v)
	if err != nil {
		return netip.Prefix{}, err
	}
	sub := strictEgressCIDR.FindSubmatch(m)
	if sub == nil {
		return netip.Prefix{}, fmt.Errorf("cilium %s manifest has no encryption-strict-egress-cidr", v)
	}
	return netip.ParsePrefix(string(sub[1]))
}

// Namespace is where the chart installs; kube-system as upstream
// recommends, since Cilium is the node's networking.
const Namespace = "kube-system"

// Install applies the manifest with server-side apply and waits for
// the cilium DaemonSet to roll out and every node to be Ready, which
// is when pods can be scheduled. Idempotent.
func Install(ctx context.Context, variant Variant, contextName string, nodes int, timeout time.Duration, logger *zap.Logger) error {
	if logger == nil {
		logger = zap.NewNop()
	}
	manifest, err := Manifest(variant)
	if err != nil {
		return err
	}
	// Before the apply, so that a cluster Cilium's strict mode would not
	// cover is left as it was. That is a cluster other tooling set up: a
	// new one has the distribution's default pod network by construction,
	// and its nodes may not have a pod CIDR yet. Not repeated after the
	// rollout: on Talos the apiserver restarts once the CNI is up.
	if err := CheckPodCIDRs(ctx, variant, contextName, logger); err != nil {
		return err
	}
	logger.Info("applying cilium manifest", zap.String("version", Version), zap.String("variant", string(variant)), zap.String("namespace", Namespace))
	apply := exec.CommandContext(ctx, "kubectl", "--context="+contextName,
		"apply", "--server-side", "--force-conflicts", "--field-manager=y-cluster", "-f", "-")
	apply.Stdin = bytes.NewReader(manifest)
	apply.Stdout = os.Stdout
	apply.Stderr = os.Stderr
	if err := apply.Run(); err != nil {
		return fmt.Errorf("kubectl apply cilium: %w", err)
	}
	logger.Info("waiting for cilium rollout", zap.Duration("timeout", timeout))
	rollout := exec.CommandContext(ctx, "kubectl", "--context="+contextName, "-n", Namespace,
		"rollout", "status", "daemonset/cilium", "--timeout="+timeout.String())
	rollout.Stdout = os.Stdout
	rollout.Stderr = os.Stderr
	if err := rollout.Run(); err != nil {
		return fmt.Errorf("cilium rollout: %w", err)
	}
	return WaitNodesReady(ctx, contextName, nodes, timeout, logger)
}

// CheckPodCIDRs fails when a node of the cluster has an IPv4 pod CIDR
// outside the variant's StrictEgressCIDR: pod traffic from and to that
// node would leave unencrypted wherever Cilium does not encapsulate
// it, which strict mode exists to prevent. Nodes without a pod CIDR
// yet are skipped. An IPv6 pod CIDR is logged, not refused: strict
// mode covers IPv4 only, and the distributions y-cluster installs run
// IPv4 pods.
func CheckPodCIDRs(ctx context.Context, variant Variant, contextName string, logger *zap.Logger) error {
	if logger == nil {
		logger = zap.NewNop()
	}
	strict, err := StrictEgressCIDR(variant)
	if err != nil {
		return err
	}
	// A few tries: on a cluster that was just bootstrapped the apiserver
	// may not answer every request yet.
	var out []byte
	for attempt := 1; ; attempt++ {
		var stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, "kubectl", "--context="+contextName, "get", "nodes", "-o", "json")
		cmd.Stderr = &stderr
		if out, err = cmd.Output(); err == nil {
			break
		}
		if attempt == 6 {
			return fmt.Errorf("kubectl get nodes: %w: %s", err, strings.TrimSpace(stderr.String()))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	outside, ipv6, err := podCIDRsOutside(out, strict)
	if err != nil {
		return err
	}
	for _, n := range ipv6 {
		logger.Warn("node has an IPv6 pod CIDR, which WireGuard strict mode does not cover", zap.String("node", n))
	}
	if len(outside) > 0 {
		return fmt.Errorf("pod CIDRs outside %s, the network Cilium's WireGuard strict mode is rendered for (%s): %s; "+
			"y-cluster installs Cilium only on a cluster that keeps its distribution's default pod network",
			strict, variant, strings.Join(outside, ", "))
	}
	return nil
}

// podCIDRsOutside reads `kubectl get nodes -o json` and returns, as
// "node=cidr", every IPv4 pod CIDR not inside strict, and the names of
// nodes with an IPv6 pod CIDR.
func podCIDRsOutside(nodesJSON []byte, strict netip.Prefix) (outside, ipv6 []string, err error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				PodCIDR  string   `json:"podCIDR"`
				PodCIDRs []string `json:"podCIDRs"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(nodesJSON, &list); err != nil {
		return nil, nil, fmt.Errorf("parse nodes: %w", err)
	}
	for _, n := range list.Items {
		cidrs := n.Spec.PodCIDRs
		if len(cidrs) == 0 && n.Spec.PodCIDR != "" {
			cidrs = []string{n.Spec.PodCIDR}
		}
		v6 := false
		for _, c := range cidrs {
			p, err := netip.ParsePrefix(c)
			if err != nil {
				return nil, nil, fmt.Errorf("node %s: pod CIDR %q: %w", n.Metadata.Name, c, err)
			}
			if !p.Addr().Is4() {
				v6 = true
				continue
			}
			if p.Bits() < strict.Bits() || !strict.Contains(p.Addr()) {
				outside = append(outside, n.Metadata.Name+"="+c)
			}
		}
		if v6 {
			ipv6 = append(ipv6, n.Metadata.Name)
		}
	}
	return outside, ipv6, nil
}

// WaitNodesReady polls until at least n nodes report Ready.
func WaitNodesReady(ctx context.Context, contextName string, n int, timeout time.Duration, logger *zap.Logger) error {
	logger.Info("waiting for nodes to be Ready", zap.Int("nodes", n), zap.Duration("timeout", timeout))
	deadline := time.Now().Add(timeout)
	for {
		out, err := exec.CommandContext(ctx, "kubectl", "--context="+contextName, "get", "nodes",
			"-o", `jsonpath={range .items[*]}{.metadata.name}={.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}`).Output()
		ready := 0
		if err == nil {
			for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				if strings.HasSuffix(line, "=True") {
					ready++
				}
			}
			if ready >= n {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%d of %d nodes Ready after %s (last: %v %s)", ready, n, timeout, err, strings.TrimSpace(string(out)))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

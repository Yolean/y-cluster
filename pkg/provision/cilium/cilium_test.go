package cilium

import (
	"strings"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/constants"
)

// The embedded manifests are what render.sh says they are: the pinned
// version, the shared settings the provisioners depend on, and each
// variant's own. WireGuard strict egress names the pod network of each
// distribution as the provisioners leave it: Talos's default, and k3s's
// default cluster-cidr (pkg/provision/k3s refuses to change it).
func TestManifests(t *testing.T) {
	if Version == "unknown" || !strings.HasPrefix(Version, "1.") {
		t.Errorf("version not readable from the manifest: %q", Version)
	}
	shared := []string{
		`enable-wireguard: "true"`,
		`encrypt-node: "true"`,
		`enable-encryption-strict-mode-egress: "true"`,
		`encryption-strict-egress-allow-remote-node-identities: "true"`,
		`enable-encryption-strict-mode-ingress: "true"`,
		`kube-proxy-replacement: "false"`,
		`ipam: "kubernetes"`,
		"kind: DaemonSet",
		"quay.io/cilium/cilium:v" + Version,
	}
	for _, c := range []struct {
		variant Variant
		want    []string
	}{
		{Talos, []string{
			`cgroup-root: "/sys/fs/cgroup"`,
			`encryption-strict-egress-cidr: "` + constants.DefaultIPv4PodCIDR + `"`,
		}},
		{K3s, []string{
			`encryption-strict-egress-cidr: "10.42.0.0/16"`,
			"cni-chaining-mode: portmap",
			`default-lb-service-ipam: "none"`,
			"/opt/cni/bin",
			"/etc/cni/net.d",
		}},
	} {
		m, err := Manifest(c.variant)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range append(shared, c.want...) {
			if !strings.Contains(string(m), want) {
				t.Errorf("%s manifest lacks %q", c.variant, want)
			}
		}
	}
	if _, err := Manifest("flannel"); err == nil {
		t.Error("unknown variant accepted")
	}
}

// helm's default for Hubble TLS generates a CA at render time, which
// would be embedded here and shared by every cluster. render.sh uses
// the chart's cronJob generator instead, so no manifest may carry a
// Secret.
func TestManifestsCarryNoSecrets(t *testing.T) {
	for _, v := range []Variant{Talos, K3s} {
		m, _ := Manifest(v)
		for _, doc := range strings.Split(string(m), "\n---") {
			if strings.Contains(doc, "\nkind: Secret\n") || strings.HasPrefix(strings.TrimSpace(doc), "kind: Secret") {
				t.Errorf("%s manifest contains a Secret:\n%.300s", v, doc)
			}
		}
		if !strings.Contains(string(m), "hubble-generate-certs") {
			t.Errorf("%s manifest lacks the in-cluster Hubble certificate generator", v)
		}
	}
}

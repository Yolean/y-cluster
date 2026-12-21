package cilium

import (
	"net/netip"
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

// StrictEgressCIDR reads each variant's strict CIDR off its manifest,
// and the manifest takes the same CIDR out of iptables masquerading
// (ipv4-native-routing-cidr): a masqueraded packet has the node's
// address as its source and passes the strict check unencrypted.
func TestStrictEgressCIDR(t *testing.T) {
	for v, want := range map[Variant]string{
		Talos: constants.DefaultIPv4PodCIDR,
		K3s:   "10.42.0.0/16",
	} {
		got, err := StrictEgressCIDR(v)
		if err != nil {
			t.Fatal(err)
		}
		if got.String() != want {
			t.Errorf("%s: strict egress CIDR %s, want %s", v, got, want)
		}
		m, _ := Manifest(v)
		if !strings.Contains(string(m), "\n  ipv4-native-routing-cidr: "+want+"\n") {
			t.Errorf("%s manifest does not exclude %s from masquerading (ipv4-native-routing-cidr)", v, want)
		}
	}
	if _, err := StrictEgressCIDR("flannel"); err == nil {
		t.Error("unknown variant accepted")
	}
}

func TestPodCIDRsOutside(t *testing.T) {
	strict := netip.MustParsePrefix("10.42.0.0/16")
	nodes := `{"items":[
	  {"metadata":{"name":"a"},"spec":{"podCIDR":"10.42.0.0/24","podCIDRs":["10.42.0.0/24"]}},
	  {"metadata":{"name":"b"},"spec":{"podCIDR":"10.42.7.0/24"}},
	  {"metadata":{"name":"new"},"spec":{}},
	  {"metadata":{"name":"custom"},"spec":{"podCIDRs":["10.50.0.0/24"]}},
	  {"metadata":{"name":"wider"},"spec":{"podCIDRs":["10.42.0.0/15"]}},
	  {"metadata":{"name":"dual"},"spec":{"podCIDRs":["10.42.3.0/24","fd00:10:42::/64"]}}
	]}`
	outside, ipv6, err := podCIDRsOutside([]byte(nodes), strict)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(outside, " "), "custom=10.50.0.0/24 wider=10.42.0.0/15"; got != want {
		t.Errorf("outside: %q, want %q", got, want)
	}
	if got, want := strings.Join(ipv6, " "), "dual"; got != want {
		t.Errorf("ipv6: %q, want %q", got, want)
	}
	if _, _, err := podCIDRsOutside([]byte(`{"items":[{"metadata":{"name":"x"},"spec":{"podCIDR":"nonsense"}}]}`), strict); err == nil {
		t.Error("unparseable pod CIDR accepted")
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

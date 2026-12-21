// Package config defines the typed `y-cluster-provision.yaml`
// surface for every provisioner, and the runtime that loads it.
//
// # Common vs provider-specific fields
//
// Every provider config struct embeds CommonConfig (in this file).
// The shared fields -- provider discriminator, instance name,
// kubeconfig context, memory, cpus, k3s install settings -- keep
// their YAML keys identical across providers so a user can switch
// provider: qemu -> provider: docker without renaming anything else
// in the file.
//
// Provider-specific fields live on the per-provider struct (qemu.go,
// docker.go). The schemagen step in cmd/internal/schemagen validates
// that no two providers declare the same own (non-embedded) yaml key,
// so a future "Memory" knob can't accidentally drift into one
// provider's specific stanza.
//
// # Generated schemas
//
// schemagen emits one schema per provider plus a portable
// common.schema.json:
//
//   - qemu.schema.json: full QEMUConfig surface;
//     `provider` narrowed to const "qemu"
//   - docker.schema.json: full DockerConfig surface;
//     `provider` narrowed to const "docker"
//   - common.schema.json: just CommonConfig; `provider` is the enum
//     of all known providers, so a config that uses only common
//     keys is portable across providers
package config

import (
	"regexp"
	"sort"
	"time"

	"github.com/Yolean/y-cluster/pkg/provision/k3s"
)

// Provider IDs. Single source of truth for both the per-provider
// `Validate()` checks and the `enum` constraint on
// CommonConfig.Provider -- schemagen reads AllProviders to build
// the enum, and per-provider schema post-processing replaces it
// with a const constraint.
const (
	ProviderQEMU           = "qemu"
	ProviderDocker         = "docker"
	ProviderMultipass      = "multipass"
	ProviderHetzner        = "hetzner"
	ProviderGlesys         = "glesys"
	ProviderHost           = "host"
	ProviderApplecontainer = "applecontainer"
)

// ProviderConfig is one provider's y-cluster-provision.yaml, as
// LoadProvision returns it. The concrete types differ in their own
// fields; what every one of them has comes through Common.
type ProviderConfig interface {
	// Common returns the fields every provider shares. All provider
	// config types get it by embedding CommonConfig.
	Common() *CommonConfig
	SetDir(dir string)
	ApplyDefaults()
	Validate() error
}

// Common implements ProviderConfig for every type that embeds
// CommonConfig.
func (c *CommonConfig) Common() *CommonConfig { return c }

// providerConfigs is where a provider is registered: its name and a
// constructor for its config type. LoadProvision dispatches through
// it, and AllProviders and schemagen's list of schemas derive from
// it, so a provider is either known to all of them or to none.
var providerConfigs = map[string]func() ProviderConfig{
	ProviderQEMU:           func() ProviderConfig { return &QEMUConfig{} },
	ProviderDocker:         func() ProviderConfig { return &DockerConfig{} },
	ProviderMultipass:      func() ProviderConfig { return &MultipassConfig{} },
	ProviderHetzner:        func() ProviderConfig { return &HetznerConfig{} },
	ProviderGlesys:         func() ProviderConfig { return &GlesysConfig{} },
	ProviderHost:           func() ProviderConfig { return &HostConfig{} },
	ProviderApplecontainer: func() ProviderConfig { return &ApplecontainerConfig{} },
}

// configOnly lists providers whose config type, validation and schema
// have landed ahead of their provisioner. Their configs load and
// validate, and get a schema; the CLI's verbs refuse them by name. A
// provider leaves this set in the change that adds its provisioner.
var configOnly = map[string]bool{}

// ConfigOnly reports whether provider is registered without a
// provisioner.
func ConfigOnly(provider string) bool { return configOnly[provider] }

// ExistingHost reports whether provider describes a k3s host that
// y-cluster does not create or remove, so it has no provisioner and
// never will: the k3s bundle, kubeconfig import and platform install
// verbs are what y-cluster does for it.
func ExistingHost(provider string) bool { return provider == ProviderHost }

// AllProviders is the canonical list, sorted, used by schemagen for
// the common-schema enum and by error messages that need to list
// supported values.
var AllProviders = func() []string {
	names := make([]string, 0, len(providerConfigs))
	for name := range providerConfigs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}()

// NewProviderConfig returns an empty config of the named provider's
// type, or nil for a name that is not registered.
func NewProviderConfig(provider string) ProviderConfig {
	if newConfig, ok := providerConfigs[provider]; ok {
		return newConfig()
	}
	return nil
}

// CommonConfig is the portable subset of `y-cluster-provision.yaml`.
// Every provider config embeds it via `yaml:",inline"` so the keys
// surface at the top level of the file. Adding a field here adds it
// to every provider's schema and to common.schema.json.
//
// Per-provider Validate() must call validateCommon to enforce the
// shared invariants (provider discriminator, k3s.version present).
type CommonConfig struct {
	Provider     string            `yaml:"provider"               json:"provider"               jsonschema:"description=Provisioner to use. Optional in the common schema -- when omitted at provision time the host is probed (multipass daemon reachable -> multipass; macOS with container system services running -> applecontainer; Linux+/dev/kvm+qemu-system-x86_64 -> qemu; else reachable docker daemon -> docker). Per-provider schemas narrow this to a single literal and keep it required."`
	Name         string            `yaml:"name,omitempty"         json:"name,omitempty"         jsonschema:"default=y-cluster,description=Cluster instance identifier; used as the docker container name / qemu -name / kubeconfig cluster name / prefix for cache files."`
	Context      string            `yaml:"context,omitempty"      json:"context,omitempty"      jsonschema:"default=local,description=kubeconfig context name to write."`
	Memory       string            `yaml:"memory,omitempty"       json:"memory,omitempty"       jsonschema:"default=8192,description=Memory in MB. qemu allocates this to the VM; docker passes it to --memory."`
	CPUs         string            `yaml:"cpus,omitempty"         json:"cpus,omitempty"         jsonschema:"default=4,description=vCPU count. qemu sets -smp; docker passes --cpus."`
	K3s          K3sConfig         `yaml:"k3s,omitempty"          json:"k3s,omitempty"          jsonschema:"description=k3s install settings. Defaults track pkg/provision/config/k3s.yaml."`
	PortForwards []PortForward     `yaml:"portForwards,omitempty" json:"portForwards,omitempty" jsonschema:"description=Host->guest TCP port forwards. Defaults to 6443/80/443 when omitted. Must include a guest:6443 entry so the host's kubectl can reach the API server."`
	Registries   Registries        `yaml:"registries,omitempty"   json:"registries,omitempty"   jsonschema:"description=k3s registries.yaml content. Written to /etc/rancher/k3s/registries.yaml on the node before k3s starts. ${VAR} substitution is supported on credential and endpoint fields."`
	Gateway      GatewayConfig     `yaml:"gateway,omitempty"      json:"gateway,omitempty"      jsonschema:"description=Bundled Envoy Gateway install. Skip the install entirely (no CRDs / controller / GatewayClass) by setting skip:true; rename the default GatewayClass via name."`
	CertManager  CertManagerConfig `yaml:"certManager,omitempty"  json:"certManager,omitempty"  jsonschema:"description=Bundled cert-manager install with y-cluster's CA ClusterIssuer. qemu, docker and applecontainer install it; skip the install entirely (no CRDs / controller / cainjector / webhook / issuers) by setting skip:true. The other providers never install it."`
	Storage      StorageConfig     `yaml:"storage,omitempty"      json:"storage,omitempty"      jsonschema:"description=Bundled local-path-provisioner install. Defaults give a predictable on-disk layout (/data/yolean/<ns>_<pvc>) and Retain reclaim so PV content survives PVC delete and an appliance upgrade rebinds the same directory by name."`
	Lifetime     LifetimeConfig    `yaml:"lifetime,omitempty"    json:"lifetime,omitempty"     jsonschema:"description=Cost-control auto-expiry. maxRun sets a wall-clock budget counted from when the cluster STARTS (not from provision); on expiry a local cluster runs onExpiry (stop by default) and a GCP appliance is deleted by GCP-native max-run-duration. Empty maxRun disables."`
}

// LifetimeConfig is the cluster-level cost-control policy. A dev
// cluster left running after a task is paused or finished is pure
// cost (host RAM/CPU locally, hourly billing in cloud); a lifetime
// makes the cluster expire on its own.
//
// The budget is always counted from when the cluster STARTS, never
// from provision time. This matters for the appliance flow: a disk
// is provisioned, exported, then imported and booted cloud-side
// possibly days later -- the countdown must begin at that boot. On
// the GCP path this falls out for free because the duration is
// handed to GCP's native max-run-duration, which GCP measures from
// instance start; locally the deadline is recomputed on each
// `y-cluster start`.
//
// MaxRun empty (or "0") disables the whole feature: a cluster
// with no lifetime runs until manually stopped.
type LifetimeConfig struct {
	// MaxRun is the wall-clock budget as a Go duration string
	// (e.g. "8h", "90m", "24h"). Empty disables. Validated to
	// parse via time.ParseDuration and be strictly positive.
	MaxRun string `yaml:"maxRun,omitempty" json:"maxRun,omitempty" jsonschema:"description=Wall-clock budget as a Go duration such as 8h or 90m. Counted from cluster start. Empty disables auto-expiry."`

	// OnExpiry is the action a LOCAL cluster takes when MaxRun
	// elapses: stop (graceful, disk preserved -- the default and
	// cheapest reversible action), pause (SIGSTOP; RAM stays
	// reserved), or teardown (delete). Ignored on the GCP
	// appliance path, which always decommissions via instance
	// delete. Defaulted to stop when MaxRun is set.
	OnExpiry string `yaml:"onExpiry,omitempty" json:"onExpiry,omitempty" jsonschema:"enum=stop,enum=pause,enum=teardown,default=stop,description=Local action on expiry. Ignored on the GCP appliance path (always deletes the instance)."`
}

// Lifetime action names. Single source of truth for the OnExpiry
// enum and the reaper's dispatch switch.
const (
	OnExpiryStop     = "stop"
	OnExpiryPause    = "pause"
	OnExpiryTeardown = "teardown"
)

// AllOnExpiry is the canonical OnExpiry value list, used by
// validation error messages.
var AllOnExpiry = []string{OnExpiryStop, OnExpiryPause, OnExpiryTeardown}

// Enabled reports whether a lifetime budget is configured.
func (l LifetimeConfig) Enabled() bool {
	return l.MaxRun != "" && l.MaxRun != "0"
}

// MaxRunDuration parses MaxRun. Returns (0, nil) when disabled so
// callers can treat "no lifetime" and "zero budget" uniformly; a
// non-nil error means MaxRun is set but unparseable, which Validate
// rejects up front.
func (l LifetimeConfig) MaxRunDuration() (time.Duration, error) {
	if !l.Enabled() {
		return 0, nil
	}
	d, err := time.ParseDuration(l.MaxRun)
	if err != nil {
		return 0, errInvalid("lifetime.maxRun %q is not a valid Go duration (e.g. 8h, 90m): %w", l.MaxRun, err)
	}
	return d, nil
}

// StorageConfig controls the local-path-provisioner install that
// y-cluster ships in place of k3s's bundled local-storage. Three
// knobs, all with defaults that suit the per-customer appliance
// model:
//
//   - Path (default /data/yolean): root directory for every PV
//     directory. Predictable and namespace-friendly so customers
//     can mount a separate disk at this path on import without
//     digging through /var/lib/rancher/k3s/storage/. Override
//     when a customer wants a different mountpoint convention.
//   - PathPattern (default `{{ .PVC.Namespace }}_{{ .PVC.Name }}`):
//     directory name for each PV beneath Path. The default omits
//     the upstream `pvc-<uuid>_` prefix so the path is reachable
//     by namespace+name alone -- which lets an appliance upgrade
//     (a fresh appliance disk) rebind to the same data directory
//     under the operator's mounted data disk just by re-creating
//     the PVC with the same namespace+name. Combined with
//     ReclaimPolicy=Retain, this is the appliance-upgrade
//     migration story.
//   - ReclaimPolicy (default Retain): PV reclaim policy on the
//     y-cluster StorageClass. Retain keeps the directory on PVC
//     delete; the customer's data outlives a stray
//     `kubectl delete pvc` and a fresh appliance install picks
//     up the same data on the next bind.
//
// All three knobs flow into pkg/provision/localstorage.Install
// via the runtime Config translation in each provisioner.
type StorageConfig struct {
	// Path is the local-path-provisioner nodePathMap default
	// path -- the directory that holds one subdirectory per PV.
	Path string `yaml:"path,omitempty" json:"path,omitempty" jsonschema:"default=/data/yolean,description=Root directory under which local-path-provisioner allocates one subdirectory per PV. Customers who attach a separate data disk should mount it here."`

	// PathPattern is the per-PV subdirectory naming template
	// (Go text/template against the local-path-provisioner
	// helper-pod variables: .PVName, .PVC.Namespace, .PVC.Name,
	// .PVC.UID).
	PathPattern string `yaml:"pathPattern,omitempty" json:"pathPattern,omitempty" jsonschema:"default={{ .PVC.Namespace }}_{{ .PVC.Name }},description=Per-PV subdirectory template (Go text/template; vars: .PVName / .PVC.Namespace / .PVC.Name / .PVC.UID). Drop .PVName for predictable upgrade rebinding; keep it if you need uniqueness across PVC delete+recreate cycles under Retain."`

	// ReclaimPolicy is applied to the y-cluster StorageClass.
	// Retain (default) preserves directories on PVC delete;
	// Delete wipes them.
	ReclaimPolicy string `yaml:"reclaimPolicy,omitempty" json:"reclaimPolicy,omitempty" jsonschema:"enum=Retain,enum=Delete,default=Retain,description=Reclaim policy on the y-cluster StorageClass. Retain preserves PV directories on PVC delete; Delete (the upstream k3s default) wipes them."`
}

// GatewayConfig controls the bundled Envoy Gateway install
// (pkg/provision/envoygateway). The knobs:
//
//   - skip: false (default)                      install CRDs, controller, default GatewayClass
//   - skip: true                                 no CRDs, controller, or GatewayClass
//   - className: <string> (default "y-cluster")  rename the default GatewayClass
//   - version + installSha256                    another Envoy Gateway release than y-cluster's pin
//   - proxyImage                                 another envoy image for the proxy fleet
//
// All-or-nothing: there is no "install controller without a default
// GatewayClass" option. A consumer that wants to ship their own
// GatewayClass should also ship their own controller install.
//
// The host-side dial address (where /etc/hosts on the developer
// machine should resolve gateway hostnames to) is exposed to
// consumers as the yolean.se/dns-hint-ip annotation on the
// GatewayClass. On the providers y-cluster runs it is derived from
// PortForwards via HostRoutableIP, a physical fact about the
// host/guest port-forward layer, not a preference. Only provider host
// sets it, as dnsHintIP: y-cluster knows nothing of how traffic reaches
// a host it did not create.
type GatewayConfig struct {
	// Skip omits the entire Envoy Gateway install (CRDs, controller,
	// GatewayClass). Useful for test clusters that don't need HTTP
	// ingress -- saves the ~50 MB image pull and a few seconds of
	// rollout. k3s --disable=traefik is still passed; if you want a
	// different ingress, install it yourself.
	Skip bool `yaml:"skip,omitempty" json:"skip,omitempty" jsonschema:"description=If true the Envoy Gateway install is skipped entirely. k3s still runs with --disable=traefik."`

	// ClassName names the default GatewayClass y-cluster applies
	// after the EG controller is up. Consumer Gateway resources
	// reference this via gatewayClassName.
	//
	// Default: y-cluster. Set to "eg" to keep compatibility with
	// consumers that hardcoded that name in pre-v0.4 cluster
	// configs (the ystack gateway-v4 surface, for one).
	//
	// Ignored when Skip is true. The default is applied in
	// applyGatewayDefaults and deliberately not as a tag default:
	// the tag pass knows nothing about Skip and would fill it in
	// for a config that asked for no install at all.
	ClassName string `yaml:"className,omitempty" json:"className,omitempty" jsonschema:"description=GatewayClass name. Default y-cluster. Consumer Gateway resources reference this via gatewayClassName. Ignored and left empty when skip is true."`

	// Resources tunes resource requests on the EG controller pod
	// and the per-Gateway envoy proxy pod. Defaults target a
	// single-user/dev cluster; bump for production-shaped load.
	// Upstream defaults are 100m/256Mi (controller) and
	// 100m/512Mi (proxy), which oversubscribe a 2GB-RAM
	// appliance node.
	Resources GatewayResources `yaml:"resources,omitempty" json:"resources,omitempty" jsonschema:"description=Resource requests for the bundled EG install. Defaults: controller 10m/64Mi and proxy 10m/128Mi. Limits are left as upstream sets them."`

	// DNSHintIP is published as the GatewayClass's
	// yolean.se/dns-hint-ip annotation. Provider host only.
	DNSHintIP string `yaml:"dnsHintIP,omitempty" json:"dnsHintIP,omitempty" jsonschema:"description=Provider host only. The IP address at which clients reach ports 80 and 443 of the host (the node's own address or that of a NAT in front of it which keeps the client address). Published on the GatewayClass as the yolean.se/dns-hint-ip annotation; empty publishes none. The other providers derive it from their port forwards."`

	// Version is the Envoy Gateway release to install in place of the
	// one this y-cluster pins (envoygateway.Version), so that a
	// cluster's reviewed config, not a y-cluster release, decides when
	// it takes a patch release. Empty is the pin. How far a cluster
	// that runs a release may move is pkg/provision/upgrade's rule,
	// checked on the cluster before anything is applied.
	//
	// A version always comes with InstallSHA256, the pinned one too:
	// this package cannot read the pin (envoygateway depends on it),
	// and a reviewed config then holds both halves of what it pins.
	Version string `yaml:"version,omitempty" json:"version,omitempty" jsonschema:"pattern=^v[0-9A-Za-z][0-9A-Za-z.+-]*$,description=Envoy Gateway release tag (vMAJOR.MINOR.PATCH) to install instead of the release this y-cluster pins; requires installSha256. A cluster that runs a release may move to a newer patch of the same minor. A newer minor needs platform install --gateway-allow-minor and is best-effort; a downgrade or a change of major is refused. Nothing that the older release had is removed."`

	// InstallSHA256 is the sha256 of Version's install.yaml, checked
	// on download and before every use of the cached file.
	InstallSHA256 string `yaml:"installSha256,omitempty" json:"installSha256,omitempty" jsonschema:"pattern=^[0-9a-fA-F]{64}$,description=The sha256 of the configured release's install.yaml: curl -sL https://github.com/envoyproxy/gateway/releases/download/<version>/install.yaml | sha256sum. Required with version. The download and every later use of the cached file are checked against it."`

	// ProxyImage replaces the envoy image that the release runs for
	// the proxy fleet, for an Envoy fix that no Envoy Gateway release
	// ships yet. It stays in effect across Envoy Gateway upgrades until
	// it is removed. The digest is required: the EnvoyProxy CR pins
	// what the config reviewed.
	ProxyImage string `yaml:"proxyImage,omitempty" json:"proxyImage,omitempty" jsonschema:"pattern=^[a-zA-Z0-9._-]+(:[0-9]+)?(/[a-zA-Z0-9._/-]+)?(:[a-zA-Z0-9._-]+)?@sha256:[a-f0-9]{64}$,description=Image of the envoy proxy fleet in place of the release's default; repository:tag@sha256:<digest>. For an Envoy fix that no Envoy Gateway release ships yet. It also overrides the default of every later Envoy Gateway release until it is removed."`
}

var (
	gatewayVersionPattern = regexp.MustCompile(`^v[0-9A-Za-z][0-9A-Za-z.+-]*$`)
	sha256Pattern         = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	// gatewayProxyImagePattern is Envoy Gateway's own validation of an
	// EnvoyProxy container image, with the digest made required.
	gatewayProxyImagePattern = regexp.MustCompile(`^[a-zA-Z0-9._-]+(:[0-9]+)?(/[a-zA-Z0-9._/-]+)?(:[a-zA-Z0-9._-]+)?@sha256:[a-f0-9]{64}$`)
)

// validateRelease checks version, installSha256 and proxyImage. That a
// version is a strict vMAJOR.MINOR.PATCH is checked against the
// cluster instead: a pre-release is allowed when it is what the
// cluster already runs.
func (g GatewayConfig) validateRelease() error {
	switch {
	case g.Version != "" && !gatewayVersionPattern.MatchString(g.Version):
		return errInvalid("gateway.version %q must be a release tag such as v1.9.2", g.Version)
	case g.Version != "" && g.InstallSHA256 == "":
		return errInvalid("gateway.version %s requires gateway.installSha256: the sha256 of https://github.com/envoyproxy/gateway/releases/download/%s/install.yaml", g.Version, g.Version)
	case g.Version == "" && g.InstallSHA256 != "":
		return errInvalid("gateway.installSha256 is set without gateway.version; set both or neither")
	case g.InstallSHA256 != "" && !sha256Pattern.MatchString(g.InstallSHA256):
		return errInvalid("gateway.installSha256 %q must be a sha256: 64 hex characters", g.InstallSHA256)
	case g.ProxyImage != "" && !gatewayProxyImagePattern.MatchString(g.ProxyImage):
		return errInvalid("gateway.proxyImage %q must be an image reference with its digest: repository:tag@sha256:<64 lowercase hex characters>", g.ProxyImage)
	}
	return nil
}

// CertManagerConfig controls the bundled cert-manager install
// (pkg/provision/certmanager): the pinned upstream release and
// y-cluster's issuers, a self-signed CA ClusterIssuer for in-cluster
// certificates. One knob:
//
//   - skip: false (default)  install cert-manager and the issuers
//   - skip: true             no cert-manager CRDs, deployments, or issuers
//
// qemu, docker and applecontainer install it. multipass, hetzner and
// glesys never do, so skip:true holds on every provider and the key
// stays portable.
type CertManagerConfig struct {
	// Skip omits the entire install. Useful for test clusters that
	// issue no certificates: saves the release manifest download, three
	// image pulls and the rollout and CA waits. Workloads that create
	// cert-manager resources, or reference y-cluster's CA issuer, fail
	// to apply on such a cluster.
	Skip bool `yaml:"skip,omitempty" json:"skip,omitempty" jsonschema:"description=If true the cert-manager install is skipped entirely: no CRDs / controller / cainjector / webhook and no y-cluster issuers."`
}

// GatewayResources groups the two pods whose resource requests
// y-cluster manages: the EG controller (Deployment in
// envoy-gateway-system) and the per-Gateway envoy proxy
// (spawned by EG via the EnvoyProxy CR our default GatewayClass
// references).
type GatewayResources struct {
	Controller ResourceRequests `yaml:"controller,omitempty" json:"controller,omitempty" jsonschema:"description=EG controller container requests. Default cpu 10m and memory 64Mi."`
	Proxy      ResourceRequests `yaml:"proxy,omitempty"      json:"proxy,omitempty"      jsonschema:"description=Per-Gateway envoy proxy container requests. Default cpu 10m and memory 128Mi."`
}

// ResourceRequests is a minimal Kubernetes-resource-style
// shape covering CPU + memory requests only. Limits are not
// modelled here on purpose: y-cluster's stance is that bursty
// idle workloads are healthier under upstream's existing
// limits than under tighter ones we'd have to guess at.
type ResourceRequests struct {
	CPU    string `yaml:"cpu,omitempty"    json:"cpu,omitempty"    jsonschema:"description=CPU request in Kubernetes notation (e.g. 10m or 0.5 or 1)."`
	Memory string `yaml:"memory,omitempty" json:"memory,omitempty" jsonschema:"description=Memory request in Kubernetes notation (e.g. 64Mi or 256Mi or 1Gi)."`
}

// applyGatewayDefaults fills ClassName + Resources when the
// install is enabled. When Skip is set everything is left as
// the user supplied it so debug logs make the operator's
// intent obvious.
func (c *CommonConfig) applyGatewayDefaults() {
	if c.Gateway.Skip {
		return
	}
	if c.Gateway.ClassName == "" {
		c.Gateway.ClassName = "y-cluster"
	}
	if c.Gateway.Resources.Controller.CPU == "" {
		c.Gateway.Resources.Controller.CPU = "10m"
	}
	if c.Gateway.Resources.Controller.Memory == "" {
		c.Gateway.Resources.Controller.Memory = "64Mi"
	}
	if c.Gateway.Resources.Proxy.CPU == "" {
		c.Gateway.Resources.Proxy.CPU = "10m"
	}
	if c.Gateway.Resources.Proxy.Memory == "" {
		c.Gateway.Resources.Proxy.Memory = "128Mi"
	}
}

// EffectiveGatewayClassName returns the GatewayClass name the
// provisioner should hand to envoygateway.Install. Empty string
// means "do not apply a GatewayClass" (because the whole install
// is skipped).
func (c CommonConfig) EffectiveGatewayClassName() string {
	if c.Gateway.Skip {
		return ""
	}
	return c.Gateway.ClassName
}

// PortForward maps a host port to a guest port. Common to all
// providers: qemu uses it for SLIRP -netdev hostfwd, docker uses
// it for container PortBindings.
type PortForward struct {
	Host  string `yaml:"host"  json:"host"  jsonschema:"description=Host port. docker: an empty string lets docker pick one. qemu: required; qemu rejects a forward without a host port."`
	Guest string `yaml:"guest" json:"guest" jsonschema:"description=Guest port to forward to."`
}

// HostRoutableIP returns the IP at which the host reaches the
// cluster's HTTP ingress (Envoy Gateway). Today the only providers
// y-cluster supports (qemu SLIRP, docker port-forwards) bind ingress
// on the host loopback, so the value is "127.0.0.1" whenever guest:80
// is in PortForwards. Empty means "no host-side dial address" --
// either no guest:80 forward, or a future provisioner topology that
// doesn't tunnel through the host (multi-VM bridged, cloud LB).
//
// The provisioner publishes this value to the cluster as the
// yolean.se/dns-hint-ip annotation on the y-cluster GatewayClass,
// so consumer tooling like ystack's y-k8s-ingress-hosts can read it
// without any user-side configuration. The value derives entirely
// from PortForwards -- there is no config field that lets the user
// influence it directly.
func (c CommonConfig) HostRoutableIP() string {
	for _, pf := range c.PortForwards {
		if pf.Guest == "80" {
			return "127.0.0.1"
		}
	}
	return ""
}

// HostAPIPort returns the host-side port mapped to guest 6443.
// Provisioners use this to surface the kubectl-facing endpoint:
// qemu rewrites the extracted kubeconfig server URL, docker does
// the same after the container starts. Empty string means there
// is no 6443 forward defined; Validate guards against this.
func (c CommonConfig) HostAPIPort() string {
	for _, pf := range c.PortForwards {
		if pf.Guest == "6443" {
			return pf.Host
		}
	}
	return ""
}

// K3sConfig controls the k3s install. The container image is
// **not** a config field -- it's derived from Version at runtime
// (MirrorImage / UpstreamImage in defaults.go) so a Version bump
// is the only edit required to switch k3s versions. The docker
// provisioner additionally probes the mirror at provision time and
// falls back to the upstream rancher/k3s image with a warning when
// the mirror has no manifest yet (typical when testing a freshly
// released version before the mirror workflow has run).
//
// Version's default is filled by schemagen from
// pkg/provision/config/k3s.yaml so a single tag bump in that file
// flows to: GHA mirror, schema default, runtime default.
type K3sConfig struct {
	Version string `yaml:"version,omitempty" json:"version,omitempty" jsonschema:"default=__K3S_TAG__,description=k3s release version e.g. vX.Y.Z+k3sN."`
	Install string `yaml:"install,omitempty" json:"install,omitempty" jsonschema:"enum=airgap,enum=script,default=airgap,description=Install strategy. airgap copies the k3s binary and its images and installer from the host cache to the node; script has the installer download the release binary on the node (on multipass and hetzner the node fetches the installer too). Default airgap on qemu and script on multipass; hetzner and glesys accept script only; docker runs the k3s image and ignores this."`

	// ServerConfig is merged over y-cluster's k3s server settings by
	// pkg/provision/k3s.CiliumServerSettings, which also says what
	// is refused.
	ServerConfig map[string]any `yaml:"serverConfig,omitempty" json:"serverConfig,omitempty" jsonschema:"description=qemu and host only. Additional k3s server settings in config.yaml form (flag names without dashes; values are strings or booleans or lists of strings) merged over y-cluster's: a key y-cluster sets as a default (write-kubeconfig-mode) is replaced; disable and tls-san entries are appended; flannel-backend and disable-network-policy and cluster-cidr and data-dir and write-kubeconfig and https-listen-port are refused because the platform depends on them. Example: {secrets-encryption: true}."`
}

// applyCommonDefaults fills defaults that the reflective tag-default
// pass can't reach: K3s.Version (data-file driven), PortForwards
// (slice default), GatewayConfig.Name (default y-cluster).
func (c *CommonConfig) applyCommonDefaults() {
	if c.K3s.Version == "" {
		c.K3s.Version = K3sDefaultVersion()
	}
	if len(c.PortForwards) == 0 {
		// y-cluster convention: API + ingress HTTP/HTTPS.
		// A user who wants a different shape can spell out their
		// own portForwards: list and replace this default
		// wholesale (including 6443, which Validate then enforces).
		c.PortForwards = []PortForward{
			{Host: "6443", Guest: "6443"},
			{Host: "80", Guest: "80"},
			{Host: "443", Guest: "443"},
		}
	}
	c.applyGatewayDefaults()
	c.applyStorageDefaults()
}

// applyStorageDefaults fills the bundled-local-storage knobs.
// All three values are independent: a user who only overrides
// Path (e.g. customer-side disk mounted at /mnt/customer-data)
// keeps the default pattern + reclaim policy.
func (c *CommonConfig) applyStorageDefaults() {
	if c.Storage.Path == "" {
		c.Storage.Path = "/data/yolean"
	}
	if c.Storage.PathPattern == "" {
		c.Storage.PathPattern = "{{ .PVC.Namespace }}_{{ .PVC.Name }}"
	}
	if c.Storage.ReclaimPolicy == "" {
		c.Storage.ReclaimPolicy = "Retain"
	}
}

// validateCommon checks invariants every provider relies on. The
// per-provider Validate methods call this first, then check their
// own fields.
//
// PortForwards is *not* validated here: providers that tunnel through
// the host (qemu SLIRP, docker port-forwards) need a guest:6443 entry
// to reach the API server and enforce that in their own Validate;
// providers that dial the guest directly (multipass, on its
// hypervisor-managed network) have no use for PortForwards at all.
func (c *CommonConfig) validateCommon(expected string) error {
	if c.Provider != expected {
		return errInvalid("provider must be %q, got %q", expected, c.Provider)
	}
	if c.K3s.Version == "" {
		return errInvalid("k3s.version is empty; check pkg/provision/config/k3s.yaml")
	}
	if err := c.Lifetime.validate(); err != nil {
		return err
	}
	// Memory and CPUs are strings because providers pass them on as
	// text, but every provider needs a whole number: qemu -m / -smp,
	// docker's byte and nano-cpu arithmetic, multipass --memory NM.
	if _, err := positiveInt(c.Memory); err != nil {
		return errInvalid("memory %q must be a positive whole number of MB", c.Memory)
	}
	if _, err := positiveInt(c.CPUs); err != nil {
		return errInvalid("cpus %q must be a positive whole number", c.CPUs)
	}
	switch c.Storage.ReclaimPolicy {
	case "Retain", "Delete":
	default:
		return errInvalid("storage.reclaimPolicy must be Retain or Delete, got %q", c.Storage.ReclaimPolicy)
	}
	if len(c.K3s.ServerConfig) > 0 {
		if expected != ProviderQEMU && expected != ProviderHost {
			return errInvalid("k3s.serverConfig applies to providers %q and %q only; %q starts k3s its own way", ProviderQEMU, ProviderHost, expected)
		}
		if err := k3s.ValidateAdditions(c.K3s.ServerConfig); err != nil {
			return errInvalid("%v", err)
		}
	}
	if err := c.Gateway.validateRelease(); err != nil {
		return err
	}
	if c.Gateway.DNSHintIP != "" {
		if expected != ProviderHost {
			return errInvalid("gateway.dnsHintIP applies to provider %q only; %q derives the hint from its port forwards", ProviderHost, expected)
		}
		if !validDNSHintIP(c.Gateway.DNSHintIP) {
			return errInvalid("gateway.dnsHintIP %q must be an IP address", c.Gateway.DNSHintIP)
		}
	}
	return c.validatePortForwards()
}

// validatePortForwards checks the forwards as far as every provider
// agrees. An empty host port is left to the provider: docker assigns
// one, qemu cannot.
func (c *CommonConfig) validatePortForwards() error {
	seenHost := map[string]bool{}
	for i, pf := range c.PortForwards {
		if !validPort(pf.Guest) {
			return errInvalid("portForwards[%d].guest %q must be a port number (1-65535)", i, pf.Guest)
		}
		if pf.Host == "" {
			continue
		}
		if !validPort(pf.Host) {
			return errInvalid("portForwards[%d].host %q must be a port number (1-65535)", i, pf.Host)
		}
		if seenHost[pf.Host] {
			return errInvalid("portForwards: host port %s is forwarded twice", pf.Host)
		}
		seenHost[pf.Host] = true
	}
	return nil
}

func validPort(s string) bool {
	n, err := positiveInt(s)
	return err == nil && n <= 65535
}

// validate enforces the lifetime invariants. A disabled lifetime
// (empty MaxRun) is always valid. When set, MaxRun must parse to a
// strictly positive duration and OnExpiry must name a known action.
func (l LifetimeConfig) validate() error {
	if !l.Enabled() {
		return nil
	}
	d, err := l.MaxRunDuration()
	if err != nil {
		return err
	}
	if d <= 0 {
		return errInvalid("lifetime.maxRun must be positive, got %q", l.MaxRun)
	}
	switch l.OnExpiry {
	case "", OnExpiryStop, OnExpiryPause, OnExpiryTeardown:
		return nil
	default:
		return errInvalid("lifetime.onExpiry must be one of %v, got %q", AllOnExpiry, l.OnExpiry)
	}
}

// requireHostAPIPort enforces the guest:6443 PortForwards invariant
// for host-tunneled providers. qemu and docker call this from their
// own Validate; multipass does not because the host dials the VM IP
// directly and PortForwards has no operational meaning there.
func (c *CommonConfig) requireHostAPIPort() error {
	if c.HostAPIPort() == "" {
		return errInvalid("portForwards must include a guest:6443 entry to reach k3s from the host")
	}
	return nil
}

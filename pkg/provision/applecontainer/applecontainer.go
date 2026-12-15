// Package applecontainer provisions a k3s cluster as a single
// container on Apple's container tool (github.com/apple/container,
// macOS 26). Each container there is its own Virtualization.framework
// micro-VM with its own kernel, so this is the docker provisioner's
// shape -- the rancher/k3s image, published ports, named volumes --
// with a VM boundary and no daemon in between.
//
// The VM never returns guest memory to macOS; a stop and start is how
// the host gets it back, which is why both are cheap here.
package applecontainer

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"runtime"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/Yolean/y-cluster/pkg/applecontainerexec"
	"github.com/Yolean/y-cluster/pkg/kubeconfig"
	"github.com/Yolean/y-cluster/pkg/provision"
	"github.com/Yolean/y-cluster/pkg/provision/certmanager"
	"github.com/Yolean/y-cluster/pkg/provision/config"
	"github.com/Yolean/y-cluster/pkg/provision/docker"
	"github.com/Yolean/y-cluster/pkg/provision/envoygateway"
	"github.com/Yolean/y-cluster/pkg/provision/k3s"
	"github.com/Yolean/y-cluster/pkg/provision/localstorage"
	"github.com/Yolean/y-cluster/pkg/provision/registries"
)

var _ provision.Cluster = (*Cluster)(nil)

// Cluster is the runtime handle for a running k3s container.
type Cluster struct {
	cfg     config.ApplecontainerConfig
	logger  *zap.Logger
	kubecfg *kubeconfig.Manager
}

// NodeIP is a static secondary address on the container's eth0 that
// k3s runs with as --node-ip. vmnet hands the container a new
// address on every start, and k3s's kube-proxy exits when the node IP
// changes. The guest kernel has no dummy module to put it on instead.
const NodeIP = "10.199.0.1"

// registriesEnv carries registries.yaml, base64-encoded, from the
// host to the entrypoint: a container that has not started cannot be
// copied into.
const registriesEnv = "Y_CLUSTER_REGISTRIES_B64"

// hostArch is a variable so that tests can cover both architectures.
var hostArch = runtime.GOARCH

// entrypointScript runs as `sh -c` ahead of k3s on every start, with
// the k3s server arguments as its own. `--read-only-path NONE` has
// already made /proc/sys writable for kubelet; mount propagation
// needs the root shared.
const entrypointScript = `set -e
mount --make-rshared /
ip addr replace ` + NodeIP + `/32 dev eth0
if [ -n "$` + registriesEnv + `" ]; then
  mkdir -p /etc/rancher/k3s
  (umask 077; printf '%s' "$` + registriesEnv + `" | base64 -d > ` + registries.Path + `)
else
  rm -f ` + registries.Path + `
fi
exec /bin/k3s server "$@"`

// stopTimeoutSecs is the grace between SIGTERM and SIGKILL, docker's
// 60 s for the same reason: the CLI's default 5 s can cut k3s off
// mid-flush.
const stopTimeoutSecs = 60

// volumeSizes caps the ext4 image behind each of docker.VolumeTargets.
// The files are sparse; without -s the CLI makes them 512 GiB.
var volumeSizes = map[string]string{
	"k3s":     "100G",
	"kubelet": "50G",
	"cni":     "1G",
	"varlog":  "10G",
}

const defaultVolumeSize = "10G"

// localNetworkHint: a denied macOS Local Network permission fails only as a refused or reset
// connection to the published ports, which the readyz wait reports as a dead apiserver.
const localNetworkHint = "the published ports reach the VM over vmnet: if macOS asked whether container-runtime-linux may find devices on local networks, it needs Allow (System Settings > Privacy & Security > Local Network)"

// CheckPrerequisites verifies the container CLI is on PATH and its
// services answer. It does not start them.
func CheckPrerequisites() error {
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("provider %s needs macOS 26 with Apple's container tool", config.ProviderApplecontainer)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return applecontainerexec.SystemStatus(ctx)
}

// Provision starts the k3s container, waits for its kubeconfig,
// merges that into the host's KUBECONFIG and installs the platform
// the docker provisioner does.
func Provision(ctx context.Context, cfg config.ApplecontainerConfig, logger *zap.Logger) (_ *Cluster, retErr error) {
	if logger == nil {
		logger = zap.NewNop()
	}

	// The vmnet helper that binds the published ports runs as this
	// user, so a refused probe is what the run would hit too.
	pf := provision.Preflight{
		HostPorts:       hostPorts(cfg),
		HostBindAddress: cfg.BindAddress,
		PortBinder:      provision.PortBinderSelf,
		ContextName:     cfg.Context,
		ContextCluster:  cfg.Name,
		KubeconfigPath:  os.Getenv("KUBECONFIG"),
	}
	if err := pf.Run(); err != nil {
		return nil, err
	}

	kubecfg, err := kubeconfig.FromEnv(cfg.Context, cfg.Name, logger)
	if err != nil {
		return nil, err
	}

	if err := CheckPrerequisites(); err != nil {
		return nil, err
	}

	image, _, err := docker.ResolveImage(ctx, cfg.K3s.Version, nil, logger)
	if err != nil {
		return nil, err
	}

	// A provision is a fresh cluster: the previous container of this
	// name goes, and with it its volumes.
	if err := applecontainerexec.Delete(ctx, cfg.Name); err != nil && !errors.Is(err, applecontainerexec.ErrNotFound) {
		return nil, err
	}
	removeVolumes(ctx, cfg.Name, logger)
	kubecfg.CleanupStale()

	regEnv, err := registriesEnvValue(cfg.Registries)
	if err != nil {
		return nil, fmt.Errorf("registries: %w", err)
	}
	args, err := runArgs(cfg, image)
	if err != nil {
		return nil, err
	}

	// From the first volume on, a failed provision removes what it
	// made: the next Provision would remove it anyway, and the error
	// carries the container's logs.
	defer func() {
		if retErr == nil {
			return
		}
		logger.Warn("applecontainer provision failed; removing the container", zap.String("name", cfg.Name), zap.Error(retErr))
		rmCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := applecontainerexec.Delete(rmCtx, cfg.Name); err != nil && !errors.Is(err, applecontainerexec.ErrNotFound) {
			logger.Warn("removing the container after the failed provision failed too", zap.Error(err))
		}
		removeVolumes(rmCtx, cfg.Name, logger)
		kubecfg.CleanupStale()
	}()

	if err := createVolumes(ctx, cfg.Name); err != nil {
		return nil, err
	}

	logger.Info("starting applecontainer",
		zap.String("image", image),
		zap.String("apiPort", cfg.HostAPIPort()),
		zap.String("memory", cfg.Memory),
		zap.String("cpus", cfg.CPUs),
	)
	// `container run` pulls the image when it is missing.
	if out, err := applecontainerexec.RunWithEnv(ctx, []string{registriesEnv + "=" + regEnv}, args...); err != nil {
		return nil, fmt.Errorf("run %s: %s: %w", cfg.Name, strings.TrimSpace(string(out)), err)
	}

	c := &Cluster{cfg: cfg, logger: logger, kubecfg: kubecfg}

	if err := c.waitForKubeconfig(ctx); err != nil {
		return nil, fmt.Errorf("wait for k3s: %w\ncontainer logs:\n%s", err, containerLogs(cfg.Name))
	}
	raw, err := c.extractKubeconfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("extract kubeconfig: %w", err)
	}
	if err := kubecfg.Import(raw); err != nil {
		return nil, fmt.Errorf("merge kubeconfig: %w", err)
	}
	if err := docker.WaitHostAPIServer(ctx, cfg.Context, logger); err != nil {
		return nil, fmt.Errorf("wait for host apiserver: %w\n%s\ncontainer logs:\n%s", err, localNetworkHint, containerLogs(cfg.Name))
	}
	logger.Info("k3s ready", zap.String("context", cfg.Context))

	if err := localstorage.Install(ctx, localstorage.Options{
		ContextName:   cfg.Context,
		Path:          cfg.Storage.Path,
		Pattern:       cfg.Storage.PathPattern,
		ReclaimPolicy: cfg.Storage.ReclaimPolicy,
		Logger:        logger,
	}); err != nil {
		return nil, fmt.Errorf("install local-path-provisioner: %w", err)
	}

	if cfg.Gateway.Skip {
		logger.Info("envoy gateway install skipped (gateway.skip)")
	} else {
		if err := envoygateway.Install(ctx, envoygateway.Options{
			Version:              cfg.Gateway.Version,
			InstallSHA256:        cfg.Gateway.InstallSHA256,
			ProxyImage:           cfg.Gateway.ProxyImage,
			ContextName:          cfg.Context,
			GatewayClassName:     cfg.Gateway.ClassName,
			DNSHintIP:            dnsHintIP(cfg),
			Logger:               logger,
			ControllerCPURequest: cfg.Gateway.Resources.Controller.CPU,
			ControllerMemRequest: cfg.Gateway.Resources.Controller.Memory,
			ProxyCPURequest:      cfg.Gateway.Resources.Proxy.CPU,
			ProxyMemRequest:      cfg.Gateway.Resources.Proxy.Memory,
			MergeGateways:        true,
		}); err != nil {
			return nil, fmt.Errorf("install envoy gateway: %w", err)
		}
		logger.Info("envoy gateway ready",
			zap.String("version", envoygateway.Release(cfg.Gateway.Version)),
			zap.String("gatewayClass", cfg.Gateway.ClassName),
		)
	}

	if cfg.CertManager.Skip {
		logger.Info("cert-manager install skipped (certManager.skip)")
	} else {
		if err := certmanager.Install(ctx, certmanager.Options{ContextName: cfg.Context, Logger: logger}); err != nil {
			return nil, fmt.Errorf("install cert-manager: %w", err)
		}
		logger.Info("cert-manager ready", zap.String("version", certmanager.Version), zap.String("issuer", certmanager.CAIssuer))
	}

	return c, nil
}

// runArgs is the `container run` argv. The registries env var is
// named without a value so the CLI copies it from its environment.
func runArgs(cfg config.ApplecontainerConfig, image string) ([]string, error) {
	if ip, err := netip.ParseAddr(cfg.BindAddress); err != nil || !ip.Is4() {
		return nil, fmt.Errorf("bindAddress %q is not an IPv4 address", cfg.BindAddress)
	}
	args := []string{
		"run", "--detach", "--progress", "none",
		"--name", cfg.Name,
		"--cpus", cfg.CPUs,
		"--memory", cfg.Memory + "M",
		// No --privileged in this runtime.
		"--cap-add", "ALL",
		"--read-only-path", "NONE",
		"--tmpfs", "/run",
		"--tmpfs", "/tmp",
		"--env", registriesEnv,
	}
	if hostArch == "arm64" {
		// Registers an x86_64 binfmt handler (flag F) in the VM, so pods
		// of amd64-only images run under Rosetta.
		args = append(args, "--rosetta")
	}
	for _, pf := range cfg.PortForwards {
		if pf.Host == "" {
			return nil, fmt.Errorf("port forward to guest %s has no host port", pf.Guest)
		}
		args = append(args, "--publish", cfg.BindAddress+":"+pf.Host+":"+pf.Guest)
	}
	for _, v := range volumes(cfg.Name) {
		args = append(args, "--volume", v.name+":"+v.target)
	}
	args = append(args, "--entrypoint", "/bin/sh", image, "-c", entrypointScript, "y-cluster-entrypoint")
	return append(args, serverArgs(cfg)...), nil
}

// serverArgs are the k3s server flags. The host reaches the published
// apiserver port at hostDialAddress, which is not an address k3s
// knows to put in its serving cert.
func serverArgs(cfg config.ApplecontainerConfig) []string {
	args := append([]string{}, k3s.DisableFlags...)
	return append(args, "--node-ip="+NodeIP, "--tls-san="+hostDialAddress(cfg))
}

// registriesEnvValue is registries.yaml base64-encoded for the
// entrypoint, empty when there are no registries.
func registriesEnvValue(r config.Registries) (string, error) {
	body, err := registries.Marshal(r)
	if err != nil || body == nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(body), nil
}

// hostPorts gathers the host ports the provision will publish.
func hostPorts(cfg config.ApplecontainerConfig) []string {
	ports := make([]string, 0, len(cfg.PortForwards))
	for _, pf := range cfg.PortForwards {
		if pf.Host != "" {
			ports = append(ports, pf.Host)
		}
	}
	return ports
}

type volume struct{ name, target, size string }

// volumes is docker.VolumeTargets with this provider's sizes, in a
// stable order.
func volumes(cluster string) []volume {
	purposes := make([]string, 0, len(docker.VolumeTargets))
	for purpose := range docker.VolumeTargets {
		purposes = append(purposes, purpose)
	}
	sort.Strings(purposes)
	vols := make([]volume, 0, len(purposes))
	for _, purpose := range purposes {
		size, ok := volumeSizes[purpose]
		if !ok {
			size = defaultVolumeSize
		}
		vols = append(vols, volume{docker.VolumeName(cluster, purpose), docker.VolumeTargets[purpose], size})
	}
	return vols
}

func createVolumes(ctx context.Context, cluster string) error {
	for _, v := range volumes(cluster) {
		if err := applecontainerexec.VolumeCreate(ctx, v.name, v.size); err != nil {
			return fmt.Errorf("create volume %s: %w", v.name, err)
		}
	}
	return nil
}

// removeVolumes deletes the cluster's volumes. Missing is not an
// error here, and the CLI does not tell missing from in use.
func removeVolumes(ctx context.Context, cluster string, logger *zap.Logger) {
	for _, v := range volumes(cluster) {
		if err := applecontainerexec.VolumeDelete(ctx, v.name); err != nil {
			logger.Debug("volume not removed", zap.String("volume", v.name), zap.Error(err))
		}
	}
}

// containerLogs returns the container's last 100 log lines for an
// error message, under its own context as the provision's may be
// what ran out.
func containerLogs(name string) []byte {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	logs, _ := applecontainerexec.Logs(ctx, name, 100)
	return logs
}

// Stop shuts the container down; its filesystem and volumes stay for
// Start. NotFound is treated as success.
func Stop(ctx context.Context, name string, logger *zap.Logger) error {
	if logger == nil {
		logger = zap.NewNop()
	}
	logger.Info("stopping applecontainer", zap.String("name", name))
	if err := applecontainerexec.Stop(ctx, name, stopTimeoutSecs); err != nil && !errors.Is(err, applecontainerexec.ErrNotFound) {
		return err
	}
	return nil
}

// Exists reports whether this host's container tool has a container
// named name, running or not. False, without asking, where the tool
// is absent or its services are down.
func Exists(ctx context.Context, name string) bool {
	if !applecontainerexec.Reachable(5 * time.Second) {
		return false
	}
	ok, err := applecontainerexec.Exists(ctx, name)
	return err == nil && ok
}

// Start starts a stopped cluster container and returns once the
// apiserver answers on the host. The kubeconfig from Provision still
// holds: the published port and the serving cert are unchanged.
func Start(ctx context.Context, name, contextName string, logger *zap.Logger) error {
	if logger == nil {
		logger = zap.NewNop()
	}
	if err := CheckPrerequisites(); err != nil {
		return err
	}
	running, err := applecontainerexec.IsRunning(ctx, name)
	if err != nil {
		return err
	}
	if running {
		logger.Info("applecontainer already running", zap.String("name", name))
	} else {
		logger.Info("starting applecontainer", zap.String("name", name))
		if err := applecontainerexec.Start(ctx, name); err != nil {
			return fmt.Errorf("start %s: %w", name, err)
		}
	}
	if err := docker.WaitHostAPIServer(ctx, contextName, logger); err != nil {
		return fmt.Errorf("%w\n%s\ncontainer logs:\n%s", err, localNetworkHint, containerLogs(name))
	}
	return nil
}

// Teardown removes the container, its volumes and the kubeconfig
// context entry.
func (c *Cluster) Teardown(keepDisk bool) error {
	return TeardownConfig(c.cfg, keepDisk, c.logger)
}

// TeardownConfig removes the container and its volumes by config.
// keepDisk is ignored for the reason docker.TeardownConfig gives: a
// provision removes the volumes before it creates a container.
func TeardownConfig(cfg config.ApplecontainerConfig, keepDisk bool, logger *zap.Logger) error {
	_ = keepDisk
	if logger == nil {
		logger = zap.NewNop()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	logger.Info("removing applecontainer", zap.String("name", cfg.Name))
	if err := applecontainerexec.Delete(ctx, cfg.Name); err != nil && !errors.Is(err, applecontainerexec.ErrNotFound) {
		return err
	}
	removeVolumes(ctx, cfg.Name, logger)
	if kubecfg, err := kubeconfig.FromEnv(cfg.Context, cfg.Name, logger); err == nil {
		kubecfg.CleanupStale()
	}
	return nil
}

// Context implements provision.Cluster.
func (c *Cluster) Context() string { return c.cfg.Context }

// NodeExec implements provision.Cluster through `container exec`.
// stdin (when non-nil) is streamed, for `ctr image import`.
func (c *Cluster) NodeExec(ctx context.Context, command string, stdin io.Reader) ([]byte, error) {
	var buf bytes.Buffer
	err := applecontainerexec.Exec(ctx, c.cfg.Name, []string{"sh", "-c", command}, stdin, &buf, &buf)
	return buf.Bytes(), err
}

// ContainerName returns the container's name.
func (c *Cluster) ContainerName() string { return c.cfg.Name }

// waitForKubeconfig polls until k3s has written its kubeconfig in
// the container.
func (c *Cluster) waitForKubeconfig(ctx context.Context) error {
	deadline := time.Now().Add(2 * time.Minute)
	for {
		out, err := c.NodeExec(ctx, "test -s "+k3s.KubeconfigPath+" && echo ok", nil)
		if err == nil && strings.Contains(string(out), "ok") {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s never appeared within 2 minutes", k3s.KubeconfigPath)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// extractKubeconfig reads the container's kubeconfig and points it at
// the published apiserver port.
func (c *Cluster) extractKubeconfig(ctx context.Context) ([]byte, error) {
	out, err := c.NodeExec(ctx, "cat "+k3s.KubeconfigPath, nil)
	if err != nil {
		return nil, fmt.Errorf("read kubeconfig: %s: %w", out, err)
	}
	return k3s.RewriteKubeconfigServer(out, hostDialAddress(c.cfg)+":"+c.cfg.HostAPIPort())
}

func hostDialAddress(cfg config.ApplecontainerConfig) string {
	return config.HostDialAddress(cfg.BindAddress)
}

// dnsHintIP is the GatewayClass address hint: where the host reaches
// the published :80, empty when no forward publishes it.
func dnsHintIP(cfg config.ApplecontainerConfig) string {
	if cfg.HostRoutableIP() == "" {
		return ""
	}
	return hostDialAddress(cfg)
}

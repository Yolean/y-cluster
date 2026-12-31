package dockerhost

import (
	"bytes"
	"compress/gzip"
	"embed"
	"encoding/base64"
	"fmt"
	"io"
	"text/template"

	"github.com/Yolean/y-cluster/pkg/dockerhost/remoteonly"
	"github.com/Yolean/y-cluster/pkg/provision/qemu"
)

// The guest definition: the files of a dockerhost guest, for the qemu
// guest on top of the provider's own user (ystack, with the provision's
// ssh key) and network configuration. Everything the guest needs comes
// from here; nothing is mounted or copied from the host besides these
// files.
//
// guest/bin holds what scripts/build-dockerhost-guest.sh builds and is not
// checked in, so a y-cluster built without it lacks it.

//go:embed guest
var guestFS embed.FS

const (
	// DockerPort is dockerd's TCP port in the guest: TLS with client
	// verification, Docker's convention for it.
	DockerPort = "2376"
	// BuildkitPort is buildkitd's TCP port in the guest, the one
	// ystack's in-cluster buildkitd uses.
	BuildkitPort = "8547"

	// guestTLSDir holds the CA certificate and the server's
	// certificate and key in the guest, for both daemons.
	guestTLSDir = "/etc/y-cluster-dockerhost/tls"
	// guestIdleCommand is the reaper's script; provision runs its
	// lease and status verbs in the guest.
	guestIdleCommand  = "/usr/local/sbin/y-cluster-dockerhost-idle"
	guestSetupCommand = "/usr/local/sbin/y-cluster-dockerhost-setup"
	// guestRemoteOnly is dockerd's authorization plugin (package remoteonly).
	guestRemoteOnly = "/usr/local/sbin/y-cluster-dockerhost-remote-only"
	// guestSysctlConf raises the inotify limits for k3s-in-docker.
	// systemd-sysctl applies it on every boot; the setup script applies
	// it on the first, which runs after systemd-sysctl.
	guestSysctlConf = "/etc/sysctl.d/90-y-cluster-dockerhost.conf"
)

type guestTemplateData struct {
	TLSDir       string
	DockerPort   string
	BuildkitPort string
	// BuildkitRoot is buildkitd's state: the build cache.
	BuildkitRoot string
	// Hosts are dockerd's listeners, empty where its command line has them.
	Hosts []string
	// RemoteOnly names dockerd's authorization plugin.
	RemoteOnly string
}

type guestFile struct {
	path, perm string
	content    []byte
}

// guestSource is an embedded guest file and where it goes.
type guestSource struct{ path, perm, src string }

// guestFiles are the server's TLS material (never the CA's key, which no
// one keeps, or the client's), the reaper's limits and every source,
// rendered with data.
func guestFiles(tls tlsMaterial, limits reaperLimits, data guestTemplateData, sources []guestSource) ([]guestFile, error) {
	data.TLSDir, data.DockerPort, data.BuildkitPort, data.RemoteOnly = guestTLSDir, DockerPort, BuildkitPort, remoteonly.PluginName
	files := []guestFile{
		{guestTLSDir + "/ca.pem", "0644", tls.CACert},
		{guestTLSDir + "/server-cert.pem", "0644", tls.ServerCert},
		{guestTLSDir + "/server-key.pem", "0600", tls.ServerKey},
		{"/etc/y-cluster-dockerhost/reaper.conf", "0644", []byte(limits.conf())},
	}
	for _, s := range append([]guestSource{
		{guestSysctlConf, "0644", "guest/sysctl.conf"},
		{"/etc/docker/daemon.json", "0644", "guest/daemon.json.tmpl"},
		{"/etc/buildkit/buildkitd.toml", "0644", "guest/buildkitd.toml.tmpl"},
		{guestIdleCommand, "0755", "guest/idle.sh"},
	}, sources...) {
		content, err := renderGuestFile(s.src, data)
		if err != nil {
			return nil, err
		}
		files = append(files, guestFile{s.path, s.perm, []byte(content)})
	}
	return files, nil
}

// guestSpec is the qemu GuestSpec of a dockerhost guest: guestFiles, the
// pins, the units and the setup script that cloud-init runs once. helper is
// remoteOnlyHelper's program.
func guestSpec(cloudImage string, tls tlsMaterial, limits reaperLimits, helper []byte) (qemu.GuestSpec, error) {
	files, err := guestFiles(tls, limits, guestTemplateData{BuildkitRoot: "/var/lib/buildkit"}, []guestSource{
		{"/etc/apt/keyrings/docker.asc", "0644", "guest/docker-apt.asc"},
		{"/etc/systemd/system/docker.service.d/y-cluster-dockerhost.conf", "0644", "guest/docker-override.conf.tmpl"},
		{"/etc/systemd/system/buildkit.service", "0644", "guest/buildkit.service"},
		{"/etc/systemd/system/y-cluster-dockerhost-remote-only.service", "0644", "guest/remote-only.service"},
		{"/etc/systemd/system/y-cluster-dockerhost-idle.service", "0644", "guest/idle.service"},
		{"/etc/systemd/system/y-cluster-dockerhost-idle.timer", "0644", "guest/idle.timer"},
		{guestSetupCommand, "0755", "guest/setup.sh"},
	})
	if err != nil {
		return qemu.GuestSpec{}, err
	}
	files = append(files, guestFile{"/etc/y-cluster-dockerhost/pins.env", "0644", []byte(pinsEnv())})
	spec := qemu.GuestSpec{CloudImage: cloudImage, RunCmd: []string{guestSetupCommand}}
	for _, f := range files {
		spec.Files = append(spec.Files, qemu.GuestFile{Path: f.path, Permissions: f.perm, Content: string(f.content)})
	}
	packed, err := gzipBytes(helper)
	if err != nil {
		return qemu.GuestSpec{}, err
	}
	spec.Files = append(spec.Files, qemu.GuestFile{
		Path: guestRemoteOnly, Permissions: "0755", Encoding: "gz+b64", Content: base64.StdEncoding.EncodeToString(packed),
	})
	return spec, nil
}

// appleGuestFiles are the applecontainer guest's: guestFiles, the scripts
// that take the place of cloud-init and systemd, and the plugin. dockerd and
// buildkitd share the one volume, so diskSize bounds both.
func appleGuestFiles(address string, tls tlsMaterial, limits reaperLimits, helper []byte) ([]guestFile, error) {
	files, err := guestFiles(tls, limits, guestTemplateData{
		BuildkitRoot: "/var/lib/docker/y-cluster-buildkit",
		Hosts:        []string{"unix:///var/run/docker.sock", "tcp://0.0.0.0:" + DockerPort},
	}, []guestSource{
		{guestBoot, "0755", "guest/applecontainer-boot.sh"},
		{"/usr/local/sbin/y-cluster-dockerhost-egress", "0755", "guest/applecontainer-egress.sh"},
	})
	if err != nil {
		return nil, err
	}
	return append(files,
		guestFile{"/etc/y-cluster-dockerhost/address", "0644", []byte(address + "\n")},
		guestFile{guestRemoteOnly, "0755", helper},
	), nil
}

// remoteOnlyHelper is the plugin's program for a guest of arch.
func remoteOnlyHelper(arch string) ([]byte, error) {
	packed, err := guestFS.ReadFile("guest/bin/remote-only-linux-" + arch + ".gz")
	if err != nil {
		return nil, fmt.Errorf("this y-cluster was built without the dockerhost guest's helper: run scripts/build-dockerhost-guest.sh in the y-cluster repository and build y-cluster again (%w)", err)
	}
	r, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func gzipBytes(data []byte) ([]byte, error) {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// renderGuestFile reads src from the embedded guest directory and, for
// a .tmpl file, executes it with data.
func renderGuestFile(src string, data guestTemplateData) (string, error) {
	raw, err := guestFS.ReadFile(src)
	if err != nil {
		return "", err
	}
	if len(src) < 5 || src[len(src)-5:] != ".tmpl" {
		return string(raw), nil
	}
	t, err := template.New(src).Option("missingkey=error").Parse(string(raw))
	if err != nil {
		return "", fmt.Errorf("parse %s: %w", src, err)
	}
	var b bytes.Buffer
	if err := t.Execute(&b, data); err != nil {
		return "", fmt.Errorf("render %s: %w", src, err)
	}
	return b.String(), nil
}

// pinsEnv is sourced by the setup script.
func pinsEnv() string {
	return fmt.Sprintf("DOCKER_DEB_VERSION='%s'\nCONTAINERD_DEB_VERSION='%s'\nBUILDKIT_VERSION='%s'\nBUILDKIT_URL='%s'\nBUILDKIT_SHA256='%s'\n",
		dockerDebVersion, containerdDebVersion, BuildKitVersion, buildkitURL, buildkitSHA256)
}

// reaperLimits are the idle reaper's limits in seconds, 0 for off.
type reaperLimits struct {
	IdleTimeout int64
	MaxAge      int64
}

func (l reaperLimits) conf() string {
	return fmt.Sprintf("IDLE_TIMEOUT=%d\nMAX_AGE=%d\n", l.IdleTimeout, l.MaxAge)
}

// leaseCommand is what provision runs in the guest, as root.
func (l reaperLimits) leaseCommand() string {
	return fmt.Sprintf("%s lease %d %d", guestIdleCommand, l.IdleTimeout, l.MaxAge)
}

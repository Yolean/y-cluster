package dockerhost

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"debug/elf"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/Yolean/y-cluster/pkg/dockerhost/remoteonly"
)

func testSpecFiles(t *testing.T) (map[string]string, map[string]string, tlsMaterial, []string) {
	t.Helper()
	m, err := issueTLS(net.ParseIP("192.168.123.2"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	spec, err := guestSpec("/images/ubuntu.img", m, reaperLimits{IdleTimeout: 28800, MaxAge: 1209600}, []byte("helper program"))
	if err != nil {
		t.Fatal(err)
	}
	if spec.CloudImage != "/images/ubuntu.img" {
		t.Errorf("cloud image %q", spec.CloudImage)
	}
	content, perms := map[string]string{}, map[string]string{}
	for _, f := range spec.Files {
		if _, dup := content[f.Path]; dup {
			t.Errorf("%s written twice", f.Path)
		}
		content[f.Path], perms[f.Path] = f.Content, f.Permissions
	}
	return content, perms, m, spec.RunCmd
}

func TestGuestSpec_TLSMaterial(t *testing.T) {
	content, perms, m, _ := testSpecFiles(t)
	if content[guestTLSDir+"/server-key.pem"] != string(m.ServerKey) || perms[guestTLSDir+"/server-key.pem"] != "0600" {
		t.Error("the server key goes to the guest, root-only")
	}
	if content[guestTLSDir+"/server-cert.pem"] != string(m.ServerCert) || content[guestTLSDir+"/ca.pem"] != string(m.CACert) {
		t.Error("the server certificate and the CA certificate go to the guest")
	}
	// The client's key stays on the host; the only key in the guest is
	// the server's.
	for path, c := range content {
		if strings.Contains(c, string(m.ClientKey)) || strings.Contains(c, string(m.ClientCert)) {
			t.Errorf("%s carries the client's certificate or key", path)
		}
		if strings.Contains(c, "PRIVATE KEY") && path != guestTLSDir+"/server-key.pem" {
			t.Errorf("%s carries a private key", path)
		}
	}
}

func TestGuestSpec_Daemons(t *testing.T) {
	content, perms, _, runcmd := testSpecFiles(t)

	var daemon map[string]any
	if err := json.Unmarshal([]byte(content["/etc/docker/daemon.json"]), &daemon); err != nil {
		t.Fatalf("daemon.json: %v", err)
	}
	if daemon["tls"] != true || daemon["tlsverify"] != true || daemon["tlscacert"] != guestTLSDir+"/ca.pem" {
		t.Errorf("dockerd must verify clients against the CA: %v", daemon)
	}
	if fmt.Sprint(daemon["authorization-plugins"]) != "["+remoteonly.PluginName+"]" {
		t.Errorf("dockerd must refuse local-only features: %v", daemon["authorization-plugins"])
	}
	if _, ok := daemon["hosts"]; ok {
		t.Error("hosts belong on the command line, next to -H fd://, not in daemon.json")
	}
	override := content["/etc/systemd/system/docker.service.d/y-cluster-dockerhost.conf"]
	if !strings.Contains(override, "ExecStart=\n") || !strings.Contains(override, "-H fd:// -H tcp://0.0.0.0:2376 ") {
		t.Errorf("docker override:\n%s", override)
	}
	if strings.Contains(override, ":2375") {
		t.Error("no plain TCP port")
	}

	if !strings.Contains(override, "Wants=y-cluster-dockerhost-remote-only.service\n") || !strings.Contains(override, "After=y-cluster-dockerhost-remote-only.service\n") {
		t.Errorf("dockerd does not start without its plugin:\n%s", override)
	}

	toml := content["/etc/buildkit/buildkitd.toml"]
	for _, want := range []string{
		`root = "/var/lib/buildkit"`,
		`"tcp://0.0.0.0:8547"`,
		`ca = "` + guestTLSDir + `/ca.pem"`,
		`cert = "` + guestTLSDir + `/server-cert.pem"`,
		`key = "` + guestTLSDir + `/server-key.pem"`,
	} {
		if !strings.Contains(toml, want) {
			t.Errorf("buildkitd.toml lacks %s:\n%s", want, toml)
		}
	}

	pins := content["/etc/y-cluster-dockerhost/pins.env"]
	for _, want := range []string{dockerDebVersion, containerdDebVersion, buildkitURL, buildkitSHA256} {
		if !strings.Contains(pins, want) {
			t.Errorf("pins.env lacks %s", want)
		}
	}
	if content["/etc/y-cluster-dockerhost/reaper.conf"] != "IDLE_TIMEOUT=28800\nMAX_AGE=1209600\n" {
		t.Errorf("reaper.conf %q", content["/etc/y-cluster-dockerhost/reaper.conf"])
	}

	for _, script := range []string{guestSetupCommand, guestIdleCommand} {
		if perms[script] != "0755" || !strings.HasPrefix(content[script], "#!/bin/sh\n") {
			t.Errorf("%s: mode %s", script, perms[script])
		}
	}
	if len(runcmd) != 1 || runcmd[0] != guestSetupCommand {
		t.Errorf("runcmd %v", runcmd)
	}
	for _, unit := range []string{"/etc/systemd/system/buildkit.service", "/etc/systemd/system/y-cluster-dockerhost-idle.timer"} {
		if !strings.Contains(content[unit], "[Install]") {
			t.Errorf("%s cannot be enabled", unit)
		}
	}
	if !strings.Contains(content[guestSetupCommand], "apt-mark hold docker-ce docker-ce-cli containerd.io") {
		t.Error("the setup holds the pinned packages")
	}
	if !strings.Contains(content[guestSetupCommand], "sha256sum -c") {
		t.Error("the setup checks BuildKit's digest")
	}
}

// dockerd in both guests finds the plugin by the name of its socket.
func TestRemoteOnlySocket(t *testing.T) {
	want := "/run/docker/plugins/" + remoteonly.PluginName + ".sock"
	content, _, _, _ := testSpecFiles(t)
	if unit := content["/etc/systemd/system/y-cluster-dockerhost-remote-only.service"]; !strings.Contains(unit, "ExecStart="+guestRemoteOnly+" "+want+"\n") {
		t.Errorf("unit:\n%s", unit)
	}
	boot, err := guestFS.ReadFile("guest/applecontainer-boot.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(boot), "plugin="+want+"\n") || !strings.Contains(string(boot), guestRemoteOnly+` "$plugin"`) {
		t.Error("the boot script starts it elsewhere")
	}
}

// A binary reaches the qemu guest through cloud-init's own decoder.
func TestGuestSpec_Helper(t *testing.T) {
	spec, err := guestSpec("/images/ubuntu.img", tlsMaterial{}, reaperLimits{}, []byte("helper program"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range spec.Files {
		if f.Path != guestRemoteOnly {
			if f.Encoding != "" {
				t.Errorf("%s is encoded", f.Path)
			}
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(f.Content)
		if err != nil {
			t.Fatal(err)
		}
		r, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		if err != nil || string(got) != "helper program" || f.Encoding != "gz+b64" || f.Permissions != "0755" {
			t.Errorf("%q, %v, %s %s", got, err, f.Encoding, f.Permissions)
		}
		return
	}
	t.Fatal("no helper in the guest")
}

// TestRemoteOnlyHelper checks what this build embeds. The programs are not
// checked in; with Y_CLUSTER_REQUIRE_GUEST_HELPER, as in the release build,
// their absence is a failure.
func TestRemoteOnlyHelper(t *testing.T) {
	for arch, machine := range map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64} {
		program, err := remoteOnlyHelper(arch)
		if err != nil {
			if os.Getenv("Y_CLUSTER_REQUIRE_GUEST_HELPER") == "" && errors.Is(err, fs.ErrNotExist) {
				if !strings.Contains(err.Error(), "scripts/build-dockerhost-guest.sh") {
					t.Errorf("the error must say how to get it: %v", err)
				}
				t.Skip(err)
			}
			t.Fatal(err)
		}
		f, err := elf.NewFile(bytes.NewReader(program))
		if err != nil {
			t.Fatalf("%s: %v", arch, err)
		}
		if f.Machine != machine {
			t.Errorf("%s: built for %s", arch, f.Machine)
		}
	}
}

func TestAppleGuest(t *testing.T) {
	m, err := issueTLS(net.ParseIP("192.168.123.254"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	files, err := appleGuestFiles("192.168.123.254", m, reaperLimits{IdleTimeout: 28800, MaxAge: 1209600}, []byte("helper program"))
	if err != nil {
		t.Fatal(err)
	}
	packed, err := tarGuestFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	content, modes := map[string]string{}, map[string]int64{}
	r := tar.NewReader(bytes.NewReader(packed))
	for {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		if h.Uid != 0 || h.Gid != 0 {
			t.Errorf("%s is not root's", h.Name)
		}
		content["/"+h.Name], modes["/"+h.Name] = string(b), h.Mode
	}
	key := guestTLSDir + "/server-key.pem"
	if content[key] != string(m.ServerKey) || modes[key] != 0o600 {
		t.Errorf("server key mode %o", modes[key])
	}
	for path, c := range content {
		if strings.Contains(c, "PRIVATE KEY") && path != key {
			t.Errorf("%s carries a private key", path)
		}
	}
	for _, script := range []string{guestBoot, guestIdleCommand, "/usr/local/sbin/y-cluster-dockerhost-egress", guestRemoteOnly} {
		if modes[script] != 0o755 {
			t.Errorf("%s: mode %o", script, modes[script])
		}
	}
	if content["/etc/y-cluster-dockerhost/address"] != "192.168.123.254\n" {
		t.Errorf("address %q", content["/etc/y-cluster-dockerhost/address"])
	}
	// No systemd, so no unit and no command line to put the listeners on.
	var daemon struct {
		Hosts     []string
		TLSVerify bool
		Plugins   []string `json:"authorization-plugins"`
	}
	if err := json.Unmarshal([]byte(content["/etc/docker/daemon.json"]), &daemon); err != nil {
		t.Fatal(err)
	}
	if strings.Join(daemon.Hosts, " ") != "unix:///var/run/docker.sock tcp://0.0.0.0:2376" || !daemon.TLSVerify || len(daemon.Plugins) != 1 {
		t.Errorf("daemon.json: %+v", daemon)
	}
	// On the volume, which outlives the container's root filesystem's size.
	if !strings.Contains(content["/etc/buildkit/buildkitd.toml"], `root = "/var/lib/docker/`) {
		t.Error("the build cache must be on the volume")
	}
}

func TestAppleRunArgs(t *testing.T) {
	cfg := Config{Provider: ProviderApplecontainer}
	cfg.ApplyDefaults()
	args := strings.Join(appleRunArgs(cfg, "n", "n-data"), " ")
	for _, want := range []string{
		"--name n --network n ", "--cpus 4 --memory 6144M ", "--volume n-data:/var/lib/docker ", dindImage + " -c while [ ! -e " + guestReadyFile,
	} {
		if !strings.Contains(args, want) {
			t.Errorf("%s\nlacks %q", args, want)
		}
	}
	// Nothing of the Mac's is mounted or published on the Mac.
	if strings.Contains(args, "--publish") || strings.Contains(args, "--mount") || strings.Count(args, "--volume") != 1 {
		t.Errorf("run args: %s", args)
	}
}

func TestAppleName(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got := appleName(paths(filepath.Join(home, ".cache", "y-cluster-dockerhost"))); got != "y-cluster-dockerhost" {
		t.Errorf("the machine's dockerhost: %s", got)
	}
	a, b := appleName(paths("/tmp/a")), appleName(paths("/tmp/b"))
	if a == b || !strings.HasPrefix(a, "y-cluster-dockerhost-") {
		t.Errorf("other state directories: %s, %s", a, b)
	}
}

// TestGuestSpec_InotifyLimits: the guest raises the inotify limits that
// k3s-in-docker needs, at least the 256 instances y-cluster's docker
// provisioner checks for, and its first boot applies them and fails
// unless they took effect (systemd-sysctl ran before cloud-init wrote
// the file).
func TestGuestSpec_InotifyLimits(t *testing.T) {
	content, perms, _, _ := testSpecFiles(t)
	conf, ok := content[guestSysctlConf]
	if !ok || perms[guestSysctlConf] != "0644" {
		t.Fatalf("%s missing or mode %q", guestSysctlConf, perms[guestSysctlConf])
	}
	if !strings.HasPrefix(guestSysctlConf, "/etc/sysctl.d/") || !strings.HasSuffix(guestSysctlConf, ".conf") {
		t.Errorf("systemd-sysctl reads only /etc/sysctl.d/*.conf: %s", guestSysctlConf)
	}
	want := map[string]int{
		"fs.inotify.max_user_instances": 1280,
		"fs.inotify.max_user_watches":   655360,
	}
	got := map[string]int{}
	for _, line := range strings.Split(conf, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, " = ")
		n, err := strconv.Atoi(value)
		if !ok || err != nil {
			t.Fatalf("line %q is not `key = number`; the setup script parses it so", line)
		}
		got[key] = n
	}
	for key, n := range want {
		if got[key] != n {
			t.Errorf("%s = %d, want %d", key, got[key], n)
		}
	}
	if len(got) != len(want) {
		t.Errorf("settings %v, want %v", got, want)
	}
	if got["fs.inotify.max_user_instances"] < 256 {
		t.Error("below the docker provisioner's prerequisite of 256 instances")
	}
	setup := content[guestSetupCommand]
	for _, wantLine := range []string{
		"sysctl_conf=" + guestSysctlConf + "\n",
		`sysctl -q -p "$sysctl_conf"`,
		`got=$(sysctl -n "$key")`,
	} {
		if !strings.Contains(setup, wantLine) {
			t.Errorf("the setup script lacks %q", wantLine)
		}
	}
}

// Docker's apt key is the anchor for dockerd and containerd in the
// guest; changing it must be a deliberate edit here.
func TestDockerAptKey_Fingerprint(t *testing.T) {
	raw, err := guestFS.ReadFile("guest/docker-apt.asc")
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(keyring) != 1 {
		t.Fatalf("want one key, got %d", len(keyring))
	}
	if got := strings.ToUpper(hex.EncodeToString(keyring[0].PrimaryKey.Fingerprint)); got != dockerAptKeyFingerprint {
		t.Fatalf("fingerprint %s, want %s", got, dockerAptKeyFingerprint)
	}
}

func TestPins(t *testing.T) {
	if !strings.HasPrefix(dockerDebVersion, "5:"+DockerVersion+"-") || !strings.HasPrefix(containerdDebVersion, ContainerdVersion+"-") {
		t.Error("deb versions must carry the pinned versions")
	}
	for url, digest := range map[string]string{buildkitURL: buildkitSHA256, buildkitURLARM64: buildkitSHA256ARM64} {
		if !strings.Contains(url, "/"+BuildKitVersion+"/buildkit-"+BuildKitVersion+".linux-") || len(digest) != 64 {
			t.Errorf("BuildKit URL and digest must match the pin: %s %s", url, digest)
		}
	}
	if want := "docker.io/library/docker:" + DockerVersion + "-dind@sha256:"; !strings.HasPrefix(dindImage, want) || len(dindImage) != len(want)+64 {
		t.Errorf("image %s", dindImage)
	}
	if !strings.Contains(dockerDebVersion, "noble") || !strings.Contains(containerdDebVersion, "noble") {
		t.Error("packages are for the guest's Ubuntu release, noble")
	}
}

func TestReaperLimits_LeaseCommand(t *testing.T) {
	if got := (reaperLimits{IdleTimeout: 600, MaxAge: 3600}).leaseCommand(); got != guestIdleCommand+" lease 600 3600" {
		t.Errorf("got %q", got)
	}
}

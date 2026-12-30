//go:build e2e && applecontainer

package e2e

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Yolean/y-cluster/pkg/dockerhost"
	"github.com/Yolean/y-cluster/pkg/provision/applecontainer"
)

// TestApplecontainerDockerhost is the dockerhost on Apple's container tool,
// driven the way a session would: provision, env, docker and buildctl. It
// has a state directory and a subnet of its own, so a dockerhost in use on
// the machine is left alone. It needs the docker CLI, not a docker daemon.
func TestApplecontainerDockerhost(t *testing.T) {
	if err := applecontainer.CheckPrerequisites(); err != nil {
		t.Fatalf("the applecontainer build tag is set but: %v", err)
	}
	t.Setenv("Y_CLUSTER_INVENTORY_DIR", t.TempDir())
	bin := buildBinary(t)
	docker, buildctl := dockerhostClients(t, bin)
	log := logger(t)
	ctx := context.Background()

	const mac, guest = "10.213.77.1", "10.213.77.254"
	dir := t.TempDir()
	cfg := dockerhost.Config{
		Provider: dockerhost.ProviderApplecontainer,
		Network:  dockerhost.Network{GuestAddress: guest + "/24"},
		MemoryMB: 2048,
		CPUs:     2,
		DiskSize: "10G",
	}
	cfg.ApplyDefaults()
	opts := dockerhost.Options{Dir: dir, Config: cfg, ImageDir: sharedDockerhostImages(t)}
	t.Cleanup(func() {
		if err := dockerhost.Teardown(dir, log); err != nil {
			t.Errorf("teardown: %v", err)
		}
	})
	provision := func(want dockerhost.Outcome) dockerhost.Result {
		t.Helper()
		start := time.Now()
		res, err := dockerhost.Provision(ctx, opts, log)
		if err != nil {
			t.Fatalf("provision: %v", err)
		}
		t.Logf("TIMING provision (%s): %s", res.Outcome, time.Since(start).Round(10*time.Millisecond))
		if res.Outcome != want {
			t.Fatalf("outcome %s, want %s", res.Outcome, want)
		}
		return res
	}
	created := provision(dockerhost.Created)

	vars, raw := dockerhostEnv(t, bin, dir)
	client := filepath.Join(dir, "client")
	for k, want := range map[string]string{
		"DOCKER_HOST":       "tcp://" + guest + ":2376",
		"DOCKER_TLS_VERIFY": "1",
		"DOCKER_CERT_PATH":  client,
		"BUILDKIT_HOST":     "tcp://" + guest + ":8547",
		"BUILDKIT_TLS_DIR":  client,
	} {
		if vars[k] != want {
			t.Errorf("%s=%q, want %q in:\n%s", k, vars[k], want, raw)
		}
	}
	cli := func(args ...string) (string, error) {
		cmd := exec.Command(bin, append([]string{"dockerhost"}, args...)...)
		cmd.Env = append(os.Environ(), dockerhost.DirEnv+"="+dir)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	status, err := cli("status")
	if err != nil {
		t.Errorf("status: %v", err)
	}
	t.Logf("status:\n%s", status)
	assertRefusesWithoutCertificate(t, guest, dockerhost.DockerPort, dockerhost.BuildkitPort, client)

	// The shell that status prints, without its terminal.
	_, shell, _ := strings.Cut(status, "shell:")
	name := strings.Fields(shell)[3]
	inGuest := func(command string) string {
		t.Helper()
		out, err := exec.Command("container", "exec", name, "sh", "-c", command).CombinedOutput()
		if err != nil {
			t.Fatalf("guest %q: %v\n%s", command, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	env := clientEnv(vars)
	components := mustClient(t, env, docker, "version", "--format", "{{range .Server.Components}}{{.Name}}={{.Version}} {{end}}")
	for _, want := range []string{"Engine=" + dockerhost.DockerVersion + " ", "containerd=v" + dockerhost.ContainerdVersion + " "} {
		if !strings.Contains(components, want) {
			t.Errorf("server components %s, want %s", components, want)
		}
	}
	if out := inGuest("buildkitd --version"); !strings.Contains(out, dockerhost.BuildKitVersion) {
		t.Errorf("buildkitd %s, want %s", out, dockerhost.BuildKitVersion)
	}
	if again := provision(dockerhost.Reused); !again.State.CreatedAt.Equal(created.State.CreatedAt) {
		t.Error("another guest")
	}

	// The reaper's check, as the boot script's loop runs it. Before anything
	// is pulled: the daemons keep registry connections for two minutes, and
	// those are use.
	mustClient(t, env, docker, "volume", "create", "survives")
	inGuest("cd /var/lib/y-cluster-dockerhost && echo 1 > created && echo 1 > lease && printf 'IDLE_TIMEOUT=600\\nMAX_AGE=0\\n' > /etc/y-cluster-dockerhost/reaper.conf")
	_ = exec.Command("container", "exec", name, "sh", "-c",
		`Y_DOCKERHOST_POWEROFF="kill 1" Y_DOCKERHOST_CONSOLE=/dev/null /usr/local/sbin/y-cluster-dockerhost-idle check`).Run()
	raw = "still running"
	for deadline := time.Now().Add(time.Minute); raw != "" && time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		_, raw = dockerhostEnv(t, bin, dir)
	}
	if raw != "" {
		t.Fatal("the idle reaper did not power the guest off")
	}
	if _, raw := dockerhostEnv(t, bin, dir, "DOCKER_CERT_PATH="+client); !strings.HasPrefix(raw, "unset DOCKER_HOST ") {
		t.Errorf("env for a shell still pointing at the stopped guest: %q", raw)
	}

	// Another address from vmnet, the same one for clients. The rest of the
	// test is on the second boot, which has to set everything up again.
	provision(dockerhost.Restarted)
	mustClient(t, env, docker, "volume", "inspect", "survives")

	mustClient(t, env, docker, "pull", "-q", "busybox:1.37")
	assertRefusesLocalOnly(t, env, docker)

	// A published port is at the guest's address.
	mustClient(t, env, docker, "run", "-d", "--name", "published", "-p", "18080:8080", "busybox:1.37",
		"sh", "-c", "echo published > /tmp/index.html && exec httpd -f -p 8080 -h /tmp")
	reached := false
	for deadline := time.Now().Add(10 * time.Second); !reached && time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if resp, err := http.Get("http://" + guest + ":18080/"); err == nil {
			_ = resp.Body.Close()
			reached = resp.StatusCode == http.StatusOK
		}
	}
	if !reached {
		t.Error("a published port does not answer at the guest's address")
	}

	// A build for each architecture, amd64 under Rosetta.
	ctxDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ctxDir, "Dockerfile"), []byte(buildContextDockerfile), 0o644); err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(t.TempDir(), "image.tar")
	mustBuildctl(t, env, buildctl, "--tlsdir", client, "build",
		"--frontend", "dockerfile.v0", "--local", "context="+ctxDir, "--local", "dockerfile="+ctxDir,
		"--opt", "platform=linux/arm64,linux/amd64", "--output", "type=oci,dest="+image)
	if fi, err := os.Stat(image); err != nil || fi.Size() < 1024 {
		t.Errorf("buildctl output: %v", err)
	}

	// What containers reach: the internet, and of the Mac the ports a test
	// gets when it listens on port 0. The first is the control for the rest.
	high, low := listenOn(t, mac, 49152, 65535), listenOn(t, mac, 20000, 49151)
	targets := []struct {
		host, port string
		reach      bool
	}{
		{"1.1.1.1", "443", true},
		{mac, high, true},
		{mac, low, false},
		{"10.0.0.1", "443", false},
		{"172.16.0.1", "443", false},
		{"192.168.0.1", "443", false},
		{"100.64.0.1", "443", false},
		{"169.254.169.254", "80", false},
	}
	for _, network := range []string{"bridge", "host"} {
		var script strings.Builder
		for _, target := range targets {
			// nc says nothing about a failure.
			to := target.host + " " + target.port
			script.WriteString("nc -z -w 3 " + to + " && echo open || timeout 3 telnet " + to + " </dev/null 2>&1; echo ---; ")
		}
		answers := strings.Split(mustClient(t, env, docker, "run", "--network", network, "busybox:1.37", "sh", "-c", script.String()), "---")
		for i, target := range targets {
			answer := strings.TrimSpace(answers[i])
			t.Logf("EXPOSURE %s container -> %s:%s: %s", network, target.host, target.port, answer)
			if target.reach != (answer == "open") {
				t.Errorf("%s container -> %s:%s: %q, want reached=%v", network, target.host, target.port, answer, target.reach)
			}
			// A refusal is the filter's; an address nobody has times out.
			if !target.reach && !strings.Contains(answer, "refused") {
				t.Errorf("%s container -> %s:%s: %q is not the filter's answer", network, target.host, target.port, answer)
			}
		}
	}

	if out := inGuest("sysctl -n fs.inotify.max_user_instances fs.inotify.max_user_watches | xargs"); out != "1280 655360" {
		t.Errorf("inotify limits: %s", out)
	}
	if out := inGuest("grep -rl 'PRIVATE KEY' /etc /root /var/lib/y-cluster-dockerhost /tmp || true"); out != "/etc/y-cluster-dockerhost/tls/server-key.pem" {
		t.Errorf("private keys in the guest: %q", out)
	}
	// Nothing of the Mac's is mounted.
	if out := inGuest("grep -E ' (virtiofs|9p|nfs) ' /proc/mounts || true"); out != "" {
		t.Errorf("shared directories: %s", out)
	}

	if out, err := cli("teardown"); err != nil {
		t.Fatalf("teardown: %v\n%s", err, out)
	}
	for _, object := range [][]string{{"inspect", name}, {"volume", "inspect", name + "-data"}, {"network", "inspect", name}} {
		if out, err := exec.Command("container", object...).CombinedOutput(); err == nil {
			t.Errorf("left after teardown: %v\n%s", object, out)
		}
	}
	for _, gone := range []string{"state.json", "client"} {
		if _, err := os.Stat(filepath.Join(dir, gone)); !os.IsNotExist(err) {
			t.Errorf("%s left after teardown", gone)
		}
	}
}

// listenOn accepts connections on a free port in a range until the test ends.
func listenOn(t *testing.T, host string, from, to int) string {
	t.Helper()
	for port := from + os.Getpid()%5000; port <= to; port++ {
		l, err := net.Listen("tcp4", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			continue
		}
		t.Cleanup(func() { _ = l.Close() })
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				_ = c.Close()
			}
		}()
		return strconv.Itoa(port)
	}
	t.Fatalf("no free port on %s in %d-%d", host, from, to)
	return ""
}

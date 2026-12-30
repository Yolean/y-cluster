//go:build e2e && (kvm || applecontainer)

package e2e

// What the dockerhost tests of both providers share: the clients, the
// environment they get and the checks every guest has to pass.

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Yolean/y-cluster/pkg/dockerhost"
)

// dockerhostClients returns the docker CLI and the buildctl command
// line, bin being the y-cluster binary under test.
func dockerhostClients(t *testing.T, bin string) (docker string, buildctl []string) {
	t.Helper()
	docker = os.Getenv("Y_CLUSTER_E2E_DOCKER")
	if docker == "" {
		p, err := exec.LookPath("docker")
		if err != nil {
			t.Skip("docker not on PATH (or set Y_CLUSTER_E2E_DOCKER); the dockerhost e2e tests drive the guest with it")
		}
		docker = p
	}
	if p := os.Getenv("Y_CLUSTER_E2E_BUILDCTL"); p != "" {
		return docker, []string{p}
	}
	return docker, []string{bin, "buildctl"}
}

func mustBuildctl(t *testing.T, env []string, buildctl []string, args ...string) string {
	t.Helper()
	return mustClient(t, env, buildctl[0], append(buildctl[1:len(buildctl):len(buildctl)], args...)...)
}

// sharedDockerhostImages keeps the verified cloud images across test
// runs; provision never prunes a directory it is given.
func sharedDockerhostImages(t *testing.T) string {
	t.Helper()
	base, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(base, "y-cluster-e2e", "dockerhost-images")
}

// dockerhostEnv runs the built binary's `dockerhost env` against dir
// and parses the export lines.
func dockerhostEnv(t *testing.T, bin, dir string, extraEnv ...string) (map[string]string, string) {
	t.Helper()
	cmd := exec.Command(bin, "dockerhost", "env")
	cmd.Env = append(append(os.Environ(), dockerhost.DirEnv+"="+dir), extraEnv...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("dockerhost env: %v", err)
	}
	vars := map[string]string{}
	re := regexp.MustCompile(`^export ([A-Z_]+)='(.*)'$`)
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		if m := re.FindStringSubmatch(sc.Text()); m != nil {
			vars[m[1]] = m[2]
		}
	}
	return vars, string(out)
}

// clientEnv is os.Environ with the contract's variables replaced.
func clientEnv(vars map[string]string) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if _, ours := vars[k]; !ours && k != "DOCKER_CONTEXT" && k != "DOCKER_CONFIG" {
			env = append(env, kv)
		}
	}
	for k, v := range vars {
		env = append(env, k+"="+v)
	}
	return env
}

func runClient(t *testing.T, env []string, name string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func mustClient(t *testing.T, env []string, name string, args ...string) string {
	t.Helper()
	out, err := runClient(t, env, name, args...)
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", filepath.Base(name), args, err, out)
	}
	return out
}

// assertRefusesWithoutCertificate checks that both ports talk
// TLS only, and only to a client with a certificate from the guest's
// CA.
func assertRefusesWithoutCertificate(t *testing.T, address, dockerPort, buildkitPort, clientDir string) {
	t.Helper()
	ca, err := os.ReadFile(filepath.Join(clientDir, "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	trust := func() *tls.Config {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(ca) {
			t.Fatal("ca.pem holds no certificate")
		}
		return &tls.Config{RootCAs: pool, ServerName: address, MinVersion: tls.VersionTLS12}
	}
	for _, port := range []string{dockerPort, buildkitPort} {
		addr := net.JoinHostPort(address, port)

		// TLS without a client certificate: the server's certificate
		// verifies, and the server ends the session.
		get := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: trust(), ForceAttemptHTTP2: true, DisableKeepAlives: true}}
		resp, err := get.Get("https://" + addr + "/_ping")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			t.Errorf("%s answered a client without a certificate: %s %q", addr, resp.Status, body)
		} else {
			t.Logf("%s without a client certificate: %v", addr, err)
		}

		// Plain TCP: no API without TLS.
		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			t.Fatalf("dial %s: %v", addr, err)
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(conn, "GET /_ping HTTP/1.1\r\nHost: x\r\n\r\n")
		reply, _ := io.ReadAll(io.LimitReader(conn, 4096))
		_ = conn.Close()
		if strings.Contains(string(reply), "\r\n\r\nOK") || strings.HasPrefix(string(reply), "HTTP/1.1 200") {
			t.Errorf("%s answered plain HTTP: %q", addr, reply)
		}
		t.Logf("%s plain HTTP: %q", addr, firstLine(string(reply)))
	}
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(l)
}

const buildContextDockerfile = "FROM busybox:1.37\nRUN echo built-in-the-dockerhost > /built\n"

// assertRefusesLocalOnly checks that the guest's dockerd refuses what works
// only when it shares a machine with its client, and says why.
func assertRefusesLocalOnly(t *testing.T, env []string, docker string) {
	t.Helper()
	for want, args := range map[string][]string{
		"bind mount of host path /etc":       {"create", "-v", "/etc:/x", "busybox:1.37"},
		"bind mount of host path /usr":       {"create", "--mount", "type=bind,src=/usr,dst=/x", "busybox:1.37"},
		"port 80/tcp published on 127.0.0.1": {"create", "-p", "127.0.0.1::80", "busybox:1.37"},
		"volume on host path /etc":           {"volume", "create", "-o", "type=none", "-o", "o=bind", "-o", "device=/etc"},
	} {
		out, err := runClient(t, env, docker, args...)
		if err == nil || !strings.Contains(out, "y-cluster dockerhost: "+want) {
			t.Errorf("docker %v: want a refusal with %q, got %v: %s", args, want, err, out)
		}
	}
	// What Testcontainers' Ryuk mounts, and a named volume.
	mustClient(t, env, docker, "create", "-v", "/var/run/docker.sock:/var/run/docker.sock", "-v", "e2e-named:/data", "-p", "80", "busybox:1.37")
}

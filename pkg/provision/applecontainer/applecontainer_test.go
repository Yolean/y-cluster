package applecontainer

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/Yolean/y-cluster/pkg/provision/config"
	"github.com/Yolean/y-cluster/pkg/provision/registries"
)

func defaultedConfig(t *testing.T) config.ApplecontainerConfig {
	t.Helper()
	c := &config.ApplecontainerConfig{}
	c.Name = "ac1"
	c.Memory = "4096"
	c.PortForwards = []config.PortForward{
		{Host: "26443", Guest: "6443"},
		{Host: "28080", Guest: "80"},
	}
	c.ApplyDefaults()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	return *c
}

// flagValues returns every value given to flag in args.
func flagValues(args []string, flag string) []string {
	var vals []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			vals = append(vals, args[i+1])
		}
	}
	return vals
}

func TestRunArgs(t *testing.T) {
	cfg := defaultedConfig(t)
	args, err := runArgs(cfg, "ghcr.io/yolean/k3s:v1")
	if err != nil {
		t.Fatal(err)
	}
	if args[0] != "run" || !slices.Contains(args, "--detach") {
		t.Fatalf("not a detached run: %v", args)
	}
	for flag, want := range map[string][]string{
		"--name":           {"ac1"},
		"--memory":         {"4096M"},
		"--cpus":           {"4"},
		"--cap-add":        {"ALL"},
		"--read-only-path": {"NONE"},
		"--tmpfs":          {"/run", "/tmp"},
		"--publish":        {"127.0.0.1:26443:6443", "127.0.0.1:28080:80"},
		"--volume":         {"ac1-cni:/var/lib/cni", "ac1-k3s:/var/lib/rancher/k3s", "ac1-kubelet:/var/lib/kubelet", "ac1-varlog:/var/log"},
		"--entrypoint":     {"/bin/sh"},
		"--env":            {registriesEnv},
	} {
		if got := flagValues(args, flag); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", flag, got, want)
		}
	}
	// Image, then the sh -c script and its $0, then k3s's flags.
	i := slices.Index(args, "ghcr.io/yolean/k3s:v1")
	if i < 0 || args[i+1] != "-c" || args[i+2] != entrypointScript || args[i+3] != "y-cluster-entrypoint" {
		t.Fatalf("image and entrypoint arguments: %v", args[i:])
	}
	if got, want := args[i+4:], serverArgs(cfg); !slices.Equal(got, want) {
		t.Errorf("server args: %v, want %v", got, want)
	}
}

func TestRunArgs_Rosetta(t *testing.T) {
	orig := hostArch
	t.Cleanup(func() { hostArch = orig })
	for arch, want := range map[string]bool{"arm64": true, "amd64": false} {
		hostArch = arch
		args, err := runArgs(defaultedConfig(t), "img")
		if err != nil {
			t.Fatal(err)
		}
		i := slices.Index(args, "img")
		if got := slices.Contains(args[:i], "--rosetta"); got != want {
			t.Errorf("%s: --rosetta before the image is %v, want %v", arch, got, want)
		}
	}
}

func TestRunArgs_BindAddress(t *testing.T) {
	cfg := defaultedConfig(t)
	cfg.BindAddress = "0.0.0.0"
	args, err := runArgs(cfg, "img")
	if err != nil {
		t.Fatal(err)
	}
	if got := flagValues(args, "--publish"); got[0] != "0.0.0.0:26443:6443" {
		t.Errorf("publish: %v", got)
	}
	cfg.BindAddress = "::1"
	if _, err := runArgs(cfg, "img"); err == nil {
		t.Error("an IPv6 bindAddress should be refused")
	}
}

// k3s's kube-proxy exits when the node IP changes, and vmnet gives
// the container a new address on every start.
func TestServerArgs(t *testing.T) {
	cfg := defaultedConfig(t)
	args := serverArgs(cfg)
	for _, want := range []string{"--node-ip=" + NodeIP, "--tls-san=127.0.0.1", "--disable=traefik"} {
		if !slices.Contains(args, want) {
			t.Errorf("server args %v lack %s", args, want)
		}
	}
	cfg.BindAddress = "192.168.1.10"
	if !slices.Contains(serverArgs(cfg), "--tls-san=192.168.1.10") {
		t.Errorf("tls-san should follow bindAddress: %v", serverArgs(cfg))
	}
}

func TestEntrypointScript_AddsTheNodeIPBeforeK3s(t *testing.T) {
	ip := strings.Index(entrypointScript, "ip addr replace "+NodeIP+"/32 dev eth0")
	k := strings.Index(entrypointScript, "exec /bin/k3s server \"$@\"")
	if ip < 0 || k < 0 || ip > k {
		t.Fatalf("script:\n%s", entrypointScript)
	}
}

// Credentials reach registries.yaml byte for byte, whatever they
// contain, and never travel in the argv that errors print.
func TestEntrypointScript_WritesRegistries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh only")
	}
	secret := `p'a"s$s` + "`w\\o\nrd"
	r := config.Registries{
		Configs: map[string]config.RegistryConfig{
			"registry.example": {Auth: &config.RegistryAuth{Username: "u", Password: secret}},
		},
	}
	want, err := registries.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	env, err := registriesEnvValue(r)
	if err != nil {
		t.Fatal(err)
	}
	args, err := runArgs(defaultedConfig(t), "img")
	if err != nil {
		t.Fatal(err)
	}
	if joined := strings.Join(args, " "); strings.Contains(joined, env) || strings.Contains(joined, "p'a") {
		t.Fatal("registries content is in the run argv")
	}

	// The script with the node's paths moved under a temp dir, no-op
	// mount and ip, and k3s replaced by a record of its arguments.
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"mount", "ip"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	argsFile := filepath.Join(dir, "k3s-args")
	script := strings.ReplaceAll(entrypointScript, "/etc/rancher/k3s", filepath.Join(dir, "etc"))
	script = strings.ReplaceAll(script, "exec /bin/k3s server", "printf '%s\\n' \"$@\" > "+argsFile+"; :")
	run := func(envValue string) {
		t.Helper()
		cmd := exec.Command("sh", "-c", script, "y-cluster-entrypoint", "--node-ip=10.199.0.1", "--tls-san=127.0.0.1")
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), registriesEnv+"="+envValue)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("script: %s: %v", out, err)
		}
	}
	run(env)
	path := filepath.Join(dir, "etc", "registries.yaml")
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("registries.yaml:\n%s\nwant:\n%s", got, want)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("registries.yaml mode: %v, %v", fi.Mode(), err)
	}
	if a, _ := os.ReadFile(argsFile); string(a) != "--node-ip=10.199.0.1\n--tls-san=127.0.0.1\n" {
		t.Errorf("k3s got %q", a)
	}

	// A start without registries leaves none behind.
	run("")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("registries.yaml should be gone: %v", err)
	}
}

func TestRegistriesEnvValue_EmptyWithoutRegistries(t *testing.T) {
	if v, err := registriesEnvValue(config.Registries{}); err != nil || v != "" {
		t.Fatalf("%q, %v", v, err)
	}
}

func TestDNSHintIP(t *testing.T) {
	cfg := defaultedConfig(t)
	if got := dnsHintIP(cfg); got != "127.0.0.1" {
		t.Errorf("with :80 published: %q", got)
	}
	cfg.PortForwards = cfg.PortForwards[:1]
	if got := dnsHintIP(cfg); got != "" {
		t.Errorf("without :80: %q", got)
	}
}

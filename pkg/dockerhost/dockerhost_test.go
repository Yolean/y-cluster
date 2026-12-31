package dockerhost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/Yolean/y-cluster/pkg/inventory"
	"github.com/Yolean/y-cluster/pkg/shquote"
)

func readyState() State {
	created := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	return State{
		Network:      Network{Ifname: "ycd0", GuestAddress: "192.168.123.2/24", Gateway: "192.168.123.1", DNS: []string{"1.1.1.1", "9.9.9.9"}},
		Address:      "192.168.123.2",
		DockerPort:   DockerPort,
		BuildkitPort: BuildkitPort,
		MemoryMB:     6144,
		CPUs:         4,
		DiskSize:     "60G",
		IdleTimeout:  "8h",
		MaxAge:       "336h",
		CreatedAt:    created,
		ReadyAt:      created.Add(3 * time.Minute),
		Pins:         currentPins(ProviderQEMU),
	}
}

func exampleHost() Config {
	c := Config{Provider: ProviderQEMU, Network: Network{Ifname: "ycd0", GuestAddress: "192.168.123.2/24"}}
	c.ApplyDefaults()
	return c
}

// fakeBackend is a guest without a VM.
type fakeBackend struct {
	backend
	up         *bool
	notReady   error
	prepareErr error
	started    int
	torndown   int
}

func (f *fakeBackend) prepare(context.Context, Options) (ImageState, error) {
	return ImageState{}, f.prepareErr
}

func (f *fakeBackend) ready(context.Context) error { return f.notReady }
func (f *fakeBackend) running() (string, bool)     { return "fake", *f.up }
func (f *fakeBackend) start(context.Context) error { f.started++; return nil }
func (f *fakeBackend) teardown() error             { f.torndown++; return nil }

func stubBackend(t *testing.T, f *fakeBackend) {
	t.Helper()
	restore := newBackend
	newBackend = func(string, paths, *zap.Logger) backend { return f }
	t.Cleanup(func() { newBackend = restore })
}

// A host that cannot run guests right now, such as a Mac after a reboot
// before `container system start`, must not cost the guest its disk.
func TestProvision_HostNotReadyLeavesTheGuest(t *testing.T) {
	t.Setenv("Y_CLUSTER_INVENTORY_DIR", t.TempDir())
	dir := t.TempDir()
	if err := saveState(paths(dir), readyState()); err != nil {
		t.Fatal(err)
	}
	down := false
	f := &fakeBackend{up: &down, notReady: errors.New("services are not running")}
	stubBackend(t, f)
	_, err := Provision(context.Background(), Options{Dir: dir, Config: exampleHost()}, nil)
	if err == nil || !strings.Contains(err.Error(), "services are not running") {
		t.Fatalf("got %v", err)
	}
	if f.started != 0 || f.torndown != 0 {
		t.Errorf("started %d, torn down %d", f.started, f.torndown)
	}
	if _, err := loadState(paths(dir)); err != nil {
		t.Errorf("state: %v", err)
	}
}

// A new guest whose image cannot be fetched must not cost the old one.
func TestProvision_FailedPrepareLeavesTheGuest(t *testing.T) {
	t.Setenv("Y_CLUSTER_INVENTORY_DIR", t.TempDir())
	dir := t.TempDir()
	if err := saveState(paths(dir), readyState()); err != nil {
		t.Fatal(err)
	}
	up := true
	f := &fakeBackend{up: &up, prepareErr: errors.New("no network")}
	stubBackend(t, f)
	bigger := exampleHost()
	bigger.MemoryMB = 8192
	if _, err := Provision(context.Background(), Options{Dir: dir, Config: bigger}, nil); err == nil || !strings.Contains(err.Error(), "no network") {
		t.Fatalf("got %v", err)
	}
	if _, err := loadState(paths(dir)); err != nil || f.torndown != 0 {
		t.Errorf("torn down %d, state: %v", f.torndown, err)
	}
}

// A guest that stops while it is waited for fails the wait at once, but one
// failed look at the host does not.
func TestWaitHealthy_GuestStopped(t *testing.T) {
	up := false
	start := time.Now()
	err := waitHealthy(context.Background(), &fakeBackend{up: &up}, readyState(), t.TempDir(), zap.NewNop())
	if err == nil || !strings.Contains(err.Error(), "stopped before its daemons answered") {
		t.Fatalf("got %v", err)
	}
	if took := time.Since(start); took < 400*time.Millisecond || took > 10*time.Second {
		t.Errorf("gave up after %s", took)
	}
}

// State written before there was a provider is a qemu guest's, on any host.
func TestState_WithoutProviderIsQEMU(t *testing.T) {
	st := readyState()
	if st.Provider != "" || st.provider() != ProviderQEMU {
		t.Errorf("provider %q", st.provider())
	}
	if _, ok := newBackend(st.provider(), paths(t.TempDir()), nil).(*qemuBackend); !ok {
		t.Error("not the qemu backend")
	}
	if _, ok := newBackend(ProviderApplecontainer, paths(t.TempDir()), nil).(*appleBackend); !ok {
		t.Error("not the applecontainer backend")
	}
}

func TestDecideExisting(t *testing.T) {
	st := readyState()
	day := 24 * time.Hour
	young := st.CreatedAt.Add(2 * day)
	old := st.CreatedAt.Add(14*day + time.Hour)
	ancient := st.CreatedAt.Add(15*day + time.Hour)
	otherPins := st
	otherPins.Pins.Docker = "29.0.0"
	notReady := st
	notReady.ReadyAt = time.Time{}
	bigger := exampleHost()
	bigger.MemoryMB = 8192
	moved := exampleHost()
	moved.Network.GuestAddress = "10.88.2.2/24"
	moved.ApplyDefaults()
	longer := exampleHost()
	longer.IdleTimeout = "12h"
	oldGuest := st
	oldGuest.Pins.Guest = 0
	apple := Config{Provider: ProviderApplecontainer}
	apple.ApplyDefaults()
	appleState := st
	appleState.Provider, appleState.Network, appleState.Pins = ProviderApplecontainer, apple.Network, currentPins(ProviderApplecontainer)
	otherImage := appleState
	otherImage.Pins.Image = "0000"

	for _, tc := range []struct {
		name    string
		st      State
		cfg     Config
		running bool
		now     time.Time
		busy    bool
		want    action
		reason  string
	}{
		{"healthy candidate", st, exampleHost(), true, young, false, actReuse, ""},
		{"limits are not drift", st, longer, true, young, false, actReuse, ""},
		{"powered off by the reaper", st, exampleHost(), false, young, false, actRestart, "stopped"},
		{"first boot never finished", notReady, exampleHost(), true, young, false, actReplace, "first boot"},
		{"more memory", st, bigger, true, young, true, actReplace, "size"},
		{"another address", st, moved, true, young, true, actReplace, "network"},
		{"past max age, idle", st, exampleHost(), true, old, false, actReplace, "past the maximum age"},
		{"past max age, in use", st, exampleHost(), true, old, true, actReuse, "past the maximum age"},
		{"past max age, stopped", st, exampleHost(), false, old, false, actReplace, "past the maximum age"},
		{"a day past max age, in use", st, exampleHost(), true, ancient, true, actReplace, "a day past"},
		{"new pins, idle", otherPins, exampleHost(), true, young, false, actReplace, "pins"},
		{"new pins, in use", otherPins, exampleHost(), true, young, true, actReuse, "pins"},
		{"an older guest definition, idle", oldGuest, exampleHost(), true, young, false, actReplace, "guest definition 1"},
		{"an older guest definition, in use", oldGuest, exampleHost(), true, young, true, actReuse, "guest definition 1"},
		{"another provider", st, apple, true, young, true, actReplace, "provider"},
		{"applecontainer", appleState, apple, true, young, false, actReuse, ""},
		{"applecontainer, another image", otherImage, apple, true, young, false, actReplace, "image sha256"},
		{"new pins, stopped", otherPins, exampleHost(), false, young, false, actReplace, "pins"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked := false
			got, reason := decideExisting(tc.st, tc.cfg, tc.running, tc.now, func() bool { asked = true; return tc.busy })
			if got != tc.want {
				t.Fatalf("got %s (%s), want %s", got, reason, tc.want)
			}
			if !strings.Contains(reason, tc.reason) {
				t.Errorf("reason %q lacks %q", reason, tc.reason)
			}
			if asked && !tc.running {
				t.Error("a stopped guest cannot be asked whether it is busy")
			}
		})
	}
}

func TestEnv(t *testing.T) {
	dir := t.TempDir()
	p := paths(dir)
	running := false
	stubBackend(t, &fakeBackend{up: &running})
	noEnv := func(string) string { return "" }

	if out, err := Env(dir, noEnv); err != nil || out != "" {
		t.Fatalf("no guest: got %q, %v", out, err)
	}

	st := readyState()
	if err := saveState(p, st); err != nil {
		t.Fatal(err)
	}
	if out, _ := Env(dir, noEnv); out != "" {
		t.Fatalf("a stopped guest prints nothing, got %q", out)
	}
	running = true
	out, err := Env(dir, noEnv)
	if err != nil {
		t.Fatal(err)
	}
	client := filepath.Join(dir, "client")
	want := "export DOCKER_HOST='tcp://192.168.123.2:2376'\n" +
		"export DOCKER_TLS_VERIFY='1'\n" +
		"export DOCKER_CERT_PATH='" + client + "'\n" +
		"export BUILDKIT_HOST='tcp://192.168.123.2:8547'\n" +
		"export BUILDKIT_TLS_DIR='" + client + "'\n"
	if out != want {
		t.Fatalf("env:\n%s\nwant:\n%s", out, want)
	}

	// A guest still in its first boot is not announced.
	booting := st
	booting.ReadyAt = time.Time{}
	if err := saveState(p, booting); err != nil {
		t.Fatal(err)
	}
	if out, _ := Env(dir, noEnv); out != "" {
		t.Fatalf("a guest in its first boot prints nothing, got %q", out)
	}

	// Gone: the shell that still points at it is reset, a shell with
	// someone else's daemon is left alone.
	running = false
	ours := func(k string) string {
		if k == "DOCKER_CERT_PATH" {
			return client
		}
		return ""
	}
	if out, _ := Env(dir, ours); out != "unset DOCKER_HOST DOCKER_TLS_VERIFY DOCKER_CERT_PATH BUILDKIT_HOST BUILDKIT_TLS_DIR\n" {
		t.Fatalf("stale variables of this dockerhost: got %q", out)
	}
	foreign := func(k string) string {
		return map[string]string{"DOCKER_HOST": "tcp://dockerd:2375", "DOCKER_CERT_PATH": "/home/u/.docker"}[k]
	}
	if out, _ := Env(dir, foreign); out != "" {
		t.Fatalf("someone else's DOCKER_HOST must be left alone, got %q", out)
	}
}

func TestState_RoundTripAndMode(t *testing.T) {
	p := paths(t.TempDir())
	if _, err := loadState(p); err != errNoState {
		t.Fatalf("want errNoState, got %v", err)
	}
	st := readyState()
	st.TestForwards = &TestForwards{SSH: "1", Docker: "2", Buildkit: "3"}
	if err := saveState(p, st); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p.state())
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("state mode %o", fi.Mode().Perm())
	}
	got, err := loadState(p)
	if err != nil {
		t.Fatal(err)
	}
	if got.Address != st.Address || !got.CreatedAt.Equal(st.CreatedAt) || got.TestForwards == nil || *got.TestForwards != *st.TestForwards {
		t.Fatalf("round trip: %+v", got)
	}
	if err := os.WriteFile(p.state(), []byte(`{"version": 99}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadState(p); err == nil || !strings.Contains(err.Error(), "unsupported state version") {
		t.Fatalf("a newer schema must be refused, got %v", err)
	}
}

func TestTeardown_NoGuest(t *testing.T) {
	t.Setenv("Y_CLUSTER_INVENTORY_DIR", t.TempDir())
	if err := Teardown(filepath.Join(t.TempDir(), "never-provisioned"), nil); err != nil {
		t.Fatal(err)
	}
	// State and certificates of a guest whose VM is already gone.
	dir := t.TempDir()
	p := paths(dir)
	if err := saveState(p, readyState()); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(p.client(), 0o700); err != nil {
		t.Fatal(err)
	}
	recordInventory(p, readyState(), nil)
	if err := Teardown(dir, nil); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{p.state(), p.client()} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("%s must be removed", gone)
		}
	}
	if recs, _ := inventory.List(); len(recs) != 0 {
		t.Errorf("inventory still lists %v", recs)
	}
}

func TestRecordInventory_TeardownCommand(t *testing.T) {
	t.Setenv("Y_CLUSTER_INVENTORY_DIR", t.TempDir())
	home := t.TempDir()
	t.Setenv("HOME", home)
	recordInventory(paths(filepath.Join(home, ".cache", "y-cluster-dockerhost")), readyState(), nil)
	recs, err := inventory.List()
	if err != nil || len(recs) != 1 {
		t.Fatalf("records %v, %v", recs, err)
	}
	if got := recs[0].TeardownCommand(); got != "y-cluster dockerhost teardown" {
		t.Errorf("default dir: %q", got)
	}
	st := readyState()
	st.TestForwards = &TestForwards{SSH: "22022", Docker: "22376", Buildkit: "28547"}
	recordInventory(paths("/tmp/e2e state"), st, nil)
	recs, _ = inventory.List()
	if got := recs[0].TeardownCommand(); got != "Y_CLUSTER_DOCKERHOST_DIR='/tmp/e2e state' y-cluster dockerhost teardown" {
		t.Errorf("other dir: %q", got)
	}
	if strings.Join(recs[0].HostPorts, ",") != "22022,22376,28547" {
		t.Errorf("host ports %v", recs[0].HostPorts)
	}
}

func TestWithLock_Exclusive(t *testing.T) {
	p := paths(t.TempDir())
	restore := lockTimeout
	lockTimeout = 300 * time.Millisecond
	t.Cleanup(func() { lockTimeout = restore })
	held := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error)
	go func() {
		done <- withLock(p, func() error { close(held); <-release; return nil })
	}()
	<-held
	if err := withLock(p, func() error { return nil }); err == nil || !strings.Contains(err.Error(), "held") {
		t.Fatalf("a second holder must wait and give up, got %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := withLock(p, func() error { return nil }); err != nil {
		t.Fatalf("the lock is free again: %v", err)
	}
	fi, err := os.Stat(p.dir())
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("state dir mode: %v %v", fi.Mode(), err)
	}
}

func TestGetStatus_NoGuest(t *testing.T) {
	s, err := GetStatus(context.Background(), t.TempDir())
	if err != nil || s.State != nil || s.Healthy() {
		t.Fatalf("got %+v, %v", s, err)
	}
}

func TestBuildkitClient(t *testing.T) {
	dir := t.TempDir()
	p := paths(dir)
	running := false
	stubBackend(t, &fakeBackend{up: &running})

	if _, _, found, err := BuildkitClient(dir); found || err != nil {
		t.Fatalf("no guest: found %v, %v", found, err)
	}

	if err := saveState(p, readyState()); err != nil {
		t.Fatal(err)
	}
	_, _, found, err := BuildkitClient(dir)
	if !found || !errors.Is(err, ErrGuestDown) {
		t.Fatalf("a stopped guest: found %v, %v", found, err)
	}
	if want := DirEnv + "=" + shquote.Quote(dir) + " y-cluster dockerhost provision"; !strings.Contains(err.Error(), want) {
		t.Errorf("%q does not say %q", err, want)
	}

	running = true
	addr, tlsDir, found, err := BuildkitClient(dir)
	if err != nil || !found {
		t.Fatalf("a running guest: found %v, %v", found, err)
	}
	if addr != "tcp://192.168.123.2:8547" || tlsDir != filepath.Join(dir, "client") {
		t.Errorf("got %s %s", addr, tlsDir)
	}
}

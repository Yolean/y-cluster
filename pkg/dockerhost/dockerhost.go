// Package dockerhost runs dockerd and buildkitd in a guest VM and tells
// clients how to reach them: builds and Testcontainers suites run on the
// host as clients of a daemon that is root only inside the guest. The
// guest is made by the qemu provider, on a tap device that root prepared
// once, or by Apple's container tool on macOS. One guest per machine,
// shared by every session of the user, reached over TLS with client
// certificates on an address of its own. The daemon is always remote to
// its clients, and refuses what only works with a local one.
// DOCKERHOST.md in the repository root is the design and the operator's
// guide.
package dockerhost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/Yolean/y-cluster/pkg/inventory"
	"github.com/Yolean/y-cluster/pkg/shquote"
)

// Options are Provision's inputs.
type Options struct {
	// Dir is the state directory, DefaultDir.
	Dir string
	// Config is defaulted and valid (LoadConfig, or ApplyDefaults and
	// Validate).
	Config Config
	// ImageDir holds the verified downloads: cloud images, or the
	// applecontainer guest's BuildKit. Empty is Dir/images, where
	// provision keeps only what the current guest was made from; a
	// directory given here is shared and never pruned.
	ImageDir string
}

// Outcome is what Provision did.
type Outcome string

const (
	// Reused: a running, healthy guest.
	Reused Outcome = "reused"
	// Restarted: a stopped guest (powered off by its idle reaper)
	// booted again from its disk, image and build caches intact.
	Restarted Outcome = "restarted"
	// Created: a new guest.
	Created Outcome = "created"
)

// Result is Provision's answer.
type Result struct {
	State   State
	Outcome Outcome
	// Replaced says why an existing guest was torn down first.
	Replaced string
}

const (
	// hardAgeGrace: past its maximum age a guest that is in use right
	// now is left alone, for this long at most.
	hardAgeGrace = 24 * time.Hour
	// readyTimeout bounds the wait for both daemons after a boot.
	readyTimeout = 3 * time.Minute
	// inventoryKey names the host inventory record. Not a kubeconfig
	// context, but unlikely to be one.
	inventoryKey = "y-cluster-dockerhost"
)

// nowFunc is a test seam.
var nowFunc = time.Now

// Provision makes sure the machine's dockerhost guest runs and answers,
// and returns its state. It is idempotent and cheap when the guest is
// healthy, so sessions call it before every build or test run; each
// call also renews the guest's lease against the idle reaper.
//
// An existing guest is reused when it runs and answers, booted again
// when its idle reaper powered it off, and replaced by a new one when it
// is older than the maximum age (once nobody uses it, and in any case a
// day later), when this y-cluster pins other daemon versions (once nobody
// uses it), when the configuration changed, or when it does not answer.
func Provision(ctx context.Context, opts Options, logger *zap.Logger) (Result, error) {
	if logger == nil {
		logger = zap.NewNop()
	}
	if err := opts.Config.Validate(); err != nil {
		return Result{}, err
	}
	p := paths(opts.Dir)
	var res Result
	err := withLock(p, func() error {
		var err error
		res, err = provisionLocked(ctx, p, opts, logger)
		return err
	})
	return res, err
}

func provisionLocked(ctx context.Context, p paths, opts Options, logger *zap.Logger) (Result, error) {
	limits, err := opts.Config.limits()
	if err != nil {
		return Result{}, err
	}
	replaced := ""
	st, err := loadState(p)
	switch {
	case errors.Is(err, errNoState):
	case err != nil:
		return Result{}, err
	default:
		b := newBackend(st.provider(), p, logger)
		// Or a guest that is fine would be replaced.
		if err := b.ready(ctx); err != nil {
			return Result{}, err
		}
		res, reason := useExisting(ctx, b, p, st, opts.Config, limits, logger)
		if res != nil {
			return *res, nil
		}
		replaced = reason
	}
	b := newBackend(opts.Config.Provider, p, logger)
	// Before an existing guest goes: a download that fails must not cost
	// it its images.
	img, err := b.prepare(ctx, opts)
	if err != nil {
		return Result{}, err
	}
	if replaced != "" {
		logger.Info("replacing the dockerhost guest", zap.String("reason", replaced))
		if err := teardownLocked(p, logger); err != nil {
			return Result{}, err
		}
	}
	res, err := create(ctx, b, img, p, opts.Config, limits, logger)
	res.Replaced = replaced
	return res, err
}

// action is decideExisting's verdict on a guest that has state.
type action string

const (
	actReuse   action = "reuse"
	actRestart action = "restart"
	actReplace action = "replace"
)

// decideExisting is the whole of provision's judgement on an existing
// guest, before anything is asked of the guest itself; busy is only
// called when the answer depends on whether someone uses the guest.
func decideExisting(st State, cfg Config, running bool, now time.Time, busy func() bool) (action, string) {
	if st.ReadyAt.IsZero() {
		return actReplace, "its first boot did not finish"
	}
	if d := drift(st, cfg); d != "" {
		return actReplace, "the configuration changed: " + d
	}
	maxAge, _ := cfg.maxAge()
	age := now.Sub(st.CreatedAt)
	if age >= maxAge+hardAgeGrace {
		return actReplace, fmt.Sprintf("it is %s old, a day past the maximum age of %s", age.Round(time.Minute), maxAge)
	}
	soft := ""
	switch {
	case age >= maxAge:
		soft = fmt.Sprintf("it is %s old, past the maximum age of %s", age.Round(time.Minute), maxAge)
	case st.Pins != currentPins(st.provider()):
		soft = fmt.Sprintf("this y-cluster pins %s, the guest runs %s", currentPins(st.provider()), st.Pins)
	}
	if !running {
		if soft != "" {
			return actReplace, soft
		}
		return actRestart, "it is stopped"
	}
	if soft != "" && !busy() {
		return actReplace, soft + ", and nobody uses it"
	}
	return actReuse, soft
}

// drift lists what of the configuration the guest was made with
// differs from cfg, beyond the reaper's limits (a lease updates those).
func drift(st State, cfg Config) string {
	if st.provider() != cfg.Provider {
		return "provider"
	}
	var d []string
	if (st.TestForwards == nil) != (cfg.TestForwards == nil) ||
		(st.TestForwards != nil && *st.TestForwards != *cfg.TestForwards) {
		d = append(d, "network mode")
	}
	if cfg.TestForwards == nil {
		a, b := st.Network, cfg.Network
		if a.Ifname != b.Ifname || a.GuestAddress != b.GuestAddress || a.Gateway != b.Gateway || strings.Join(a.DNS, ",") != strings.Join(b.DNS, ",") {
			d = append(d, "network")
		}
	}
	if st.MemoryMB != cfg.MemoryMB || st.CPUs != cfg.CPUs || st.DiskSize != cfg.DiskSize {
		d = append(d, "size")
	}
	return strings.Join(d, ", ")
}

// useExisting reuses or restarts the guest st describes. A nil result
// means it has to be replaced, for the reason given.
func useExisting(ctx context.Context, b backend, p paths, st State, cfg Config, limits reaperLimits, logger *zap.Logger) (*Result, string) {
	_, running := b.running()
	busy := func() bool { return guestBusy(ctx, b, logger) }
	act, reason := decideExisting(st, cfg, running, nowFunc(), busy)
	switch act {
	case actReplace:
		return nil, reason
	case actRestart:
		logger.Info("booting the stopped dockerhost guest from its disk")
		if err := b.start(ctx); err != nil {
			return nil, "it did not boot again: " + err.Error()
		}
		if err := waitHealthy(ctx, b, st, p.client(), logger); err != nil {
			return nil, "it did not answer after booting again: " + err.Error()
		}
		st.BootedAt = nowFunc()
	default:
		if reason != "" {
			logger.Warn("dockerhost guest kept while in use; it is replaced once idle", zap.String("why", reason))
		}
		if h := checkHealth(ctx, st, p.client()); !h.OK() {
			return nil, "it does not answer: " + h.Err().Error()
		}
	}
	renewLease(ctx, b, limits, logger)
	st.IdleTimeout, st.MaxAge = cfg.IdleTimeout, cfg.MaxAge
	if err := saveState(p, st); err != nil {
		logger.Warn("could not save dockerhost state", zap.Error(err))
	}
	recordInventory(p, st, logger)
	out := Reused
	if act == actRestart {
		out = Restarted
	}
	return &Result{State: st, Outcome: out}, ""
}

// create makes a new guest from what b prepared. On failure the half-made guest is torn
// down, its console log kept as last-failure-console.log.
func create(ctx context.Context, b backend, img ImageState, p paths, cfg Config, limits reaperLimits, logger *zap.Logger) (Result, error) {
	ep := cfg.endpoint()
	now := nowFunc()
	material, err := issueTLS(ep.Address, now)
	if err != nil {
		return Result{}, err
	}
	st := State{
		Provider:     cfg.Provider,
		TestForwards: cfg.TestForwards,
		Address:      ep.Address.String(),
		DockerPort:   ep.DockerPort,
		BuildkitPort: ep.BuildkitPort,
		MemoryMB:     cfg.MemoryMB,
		CPUs:         cfg.CPUs,
		DiskSize:     cfg.DiskSize,
		IdleTimeout:  cfg.IdleTimeout,
		MaxAge:       cfg.MaxAge,
		CreatedAt:    now,
		CertNotAfter: material.NotAfter,
		CloudImage:   img,
		Pins:         currentPins(cfg.Provider),
	}
	if cfg.TestForwards == nil {
		st.Network = cfg.Network
	}
	// Recorded before anything is started, so a teardown finds a guest
	// whose provision was interrupted.
	if err := saveState(p, st); err != nil {
		return Result{}, err
	}
	fail := func(err error) (Result, error) {
		keepConsoleLog(b, p, logger)
		logger.Warn("dockerhost provision failed; removing the half-made guest", zap.Error(err))
		if terr := teardownLocked(p, logger); terr != nil {
			logger.Warn("teardown after the failed provision failed too", zap.Error(terr))
		}
		return Result{}, err
	}
	if err := writeClientDir(p.client(), material); err != nil {
		return fail(err)
	}
	logger.Info("creating the dockerhost guest",
		zap.String("provider", cfg.Provider),
		zap.String("address", st.Address),
		zap.String("image", img.SHA256[:16]),
		zap.String("docker", DockerVersion), zap.String("containerd", ContainerdVersion), zap.String("buildkit", BuildKitVersion))
	if err := b.boot(ctx, cfg, material, limits); err != nil {
		return fail(err)
	}
	if err := waitHealthy(ctx, b, st, p.client(), logger); err != nil {
		return fail(err)
	}
	st.ReadyAt = nowFunc()
	st.BootedAt = st.ReadyAt
	if err := saveState(p, st); err != nil {
		return fail(err)
	}
	recordInventory(p, st, logger)
	return Result{State: st, Outcome: Created}, nil
}

// waitHealthy polls both daemons until they answer, or the guest stops.
func waitHealthy(ctx context.Context, b backend, st State, clientDir string, logger *zap.Logger) error {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	missing := 0
	for {
		h := checkHealth(ctx, st, clientDir)
		if h.OK() {
			logger.Info("dockerd and buildkitd answer over TLS", zap.String("dockerd", h.Docker))
			return nil
		}
		// Twice: the caller replaces the guest, and one failed look at the
		// host is no reason to.
		if _, running := b.running(); running {
			missing = 0
		} else if missing++; missing > 1 {
			return fmt.Errorf("the guest stopped before its daemons answered: %w", h.Err())
		}
		select {
		case <-ctx.Done():
			err := fmt.Errorf("no answer within %s: %w", readyTimeout, h.Err())
			if hint := b.unreachableHint(); hint != "" {
				err = fmt.Errorf("%w\n%s", err, hint)
			}
			return err
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// renewLease tells the guest's idle reaper that someone wants the
// guest, and passes it the current limits. Best-effort.
func renewLease(ctx context.Context, b backend, limits reaperLimits, logger *zap.Logger) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if out, err := b.exec(ctx, limits.leaseCommand()); err != nil {
		logger.Warn("could not renew the guest's lease; its idle reaper counts from the last renewal", zap.Error(err), zap.ByteString("output", out))
	}
}

// guestBusy asks the guest's reaper whether anyone uses it. Unknown
// reads as idle: a guest that cannot answer is no one's.
func guestBusy(ctx context.Context, b backend, logger *zap.Logger) bool {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := b.exec(ctx, guestIdleCommand+" status")
	if err != nil {
		logger.Warn("could not ask the guest whether it is in use", zap.Error(err))
		return false
	}
	return strings.TrimSpace(string(out)) == "busy"
}

func keepConsoleLog(b backend, p paths, logger *zap.Logger) {
	data := b.console()
	if len(data) == 0 {
		return
	}
	dst := filepath.Join(p.dir(), "last-failure-console.log")
	if err := os.WriteFile(dst, data, 0o600); err == nil {
		logger.Info("kept the failed guest's console log", zap.String("path", dst))
	}
}

// Teardown stops and removes the guest, its disk, its certificates and
// its state. The verified downloads stay for the next provision.
// Idempotent.
func Teardown(dir string, logger *zap.Logger) error {
	if logger == nil {
		logger = zap.NewNop()
	}
	p := paths(dir)
	if _, err := os.Stat(p.dir()); os.IsNotExist(err) {
		logger.Info("no dockerhost on this machine", zap.String("dir", p.dir()))
		return nil
	}
	return withLock(p, func() error { return teardownLocked(p, logger) })
}

func teardownLocked(p paths, logger *zap.Logger) error {
	provider := defaultProvider()
	if st, err := loadState(p); err == nil {
		provider = st.provider()
	}
	if err := newBackend(provider, p, logger).teardown(); err != nil {
		return err
	}
	if err := os.RemoveAll(p.client()); err != nil {
		return err
	}
	if err := os.Remove(p.state()); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := inventory.Remove(inventoryKey); err != nil {
		logger.Warn("inventory record removal failed", zap.Error(err))
	}
	return nil
}

func recordInventory(p paths, st State, logger *zap.Logger) {
	rec := inventory.Record{
		Context:   inventoryKey,
		Name:      guestName,
		Provider:  "dockerhost",
		ConfigDir: p.dir(),
		Teardown:  teardownCommand(p),
	}
	if f := st.TestForwards; f != nil {
		rec.HostPorts = []string{f.SSH, f.Docker, f.Buildkit}
	}
	if err := inventory.Save(rec); err != nil {
		logger.Warn("inventory record write failed", zap.Error(err))
	}
}

func teardownCommand(p paths) string { return command(p, "teardown") }

// command is the y-cluster dockerhost command line for the state
// directory p, with DirEnv only when p is not the default.
func command(p paths, sub string) string {
	if isDefaultDir(p) {
		return "y-cluster dockerhost " + sub
	}
	return DirEnv + "=" + shquote.Quote(p.dir()) + " y-cluster dockerhost " + sub
}

// EnvVars are the variables of the client contract, in the order Env
// prints them.
var EnvVars = []string{"DOCKER_HOST", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH", "BUILDKIT_HOST", "BUILDKIT_TLS_DIR"}

// Env returns the shell lines `eval "$(y-cluster dockerhost env)"`
// runs. With a guest that runs, the contract:
//
//	export DOCKER_HOST=tcp://<guest address>:2376
//	export DOCKER_TLS_VERIFY=1
//	export DOCKER_CERT_PATH=<client dir>
//	export BUILDKIT_HOST=tcp://<guest address>:8547
//	export BUILDKIT_TLS_DIR=<client dir>
//
// Without one, nothing: a machine with plain Docker, or with a
// DOCKER_HOST someone set on purpose, keeps what it has. The one
// exception is a shell that still carries this dockerhost's own
// variables (DOCKER_CERT_PATH or BUILDKIT_TLS_DIR is this machine's
// client directory): it gets an unset line for all five, so it falls
// back to the local socket instead of dialing a guest that is gone.
// getenv is the calling shell's environment.
func Env(dir string, getenv func(string) string) (string, error) {
	p := paths(dir)
	st, err := loadState(p)
	if err != nil && !errors.Is(err, errNoState) {
		return "", err
	}
	if err == nil && !st.ReadyAt.IsZero() {
		if _, running := newBackend(st.provider(), p, nil).running(); running {
			return renderEnv(st, p.client()), nil
		}
	}
	if c := p.client(); getenv("DOCKER_CERT_PATH") == c || getenv("BUILDKIT_TLS_DIR") == c {
		return "unset " + strings.Join(EnvVars, " ") + "\n", nil
	}
	return "", nil
}

// ErrGuestDown is BuildkitClient's answer for a guest that was
// provisioned but does not run, for instance after the idle reaper
// powered it off. Its message says how to start it again.
var ErrGuestDown = errors.New("the dockerhost guest does not run")

// BuildkitClient returns the buildkitd address and TLS client directory
// of the guest in dir, the BUILDKIT_HOST and BUILDKIT_TLS_DIR that Env
// exports. found is false when no guest was provisioned. Never dials the
// guest, as Env does not.
func BuildkitClient(dir string) (addr, tlsDir string, found bool, err error) {
	p := paths(dir)
	st, err := loadState(p)
	if errors.Is(err, errNoState) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", true, err
	}
	if _, running := newBackend(st.provider(), p, nil).running(); !running || st.ReadyAt.IsZero() {
		return "", "", true, fmt.Errorf("%w: start it with `%s`", ErrGuestDown, command(p, "provision"))
	}
	return st.BuildkitHostURL(), p.client(), true, nil
}

func renderEnv(st State, clientDir string) string {
	values := map[string]string{
		"DOCKER_HOST":       st.DockerHostURL(),
		"DOCKER_TLS_VERIFY": "1",
		"DOCKER_CERT_PATH":  clientDir,
		"BUILDKIT_HOST":     st.BuildkitHostURL(),
		"BUILDKIT_TLS_DIR":  clientDir,
	}
	var b strings.Builder
	for _, k := range EnvVars {
		fmt.Fprintf(&b, "export %s=%s\n", k, shquote.Quote(values[k]))
	}
	return b.String()
}

// Status is what `y-cluster dockerhost status` reports.
type Status struct {
	Dir       string
	State     *State
	Provider  string
	Running   bool
	Process   string // what a running guest is on the host: a pid, a container
	Health    *Health
	Activity  string // busy, idle, or why it is unknown
	Shell     string // the command that opens a shell in the guest
	ClientDir string
}

// Healthy reports a guest that runs and answers.
func (s Status) Healthy() bool { return s.Running && s.Health != nil && s.Health.OK() }

// GetStatus reads the state and, when the guest runs, asks it.
func GetStatus(ctx context.Context, dir string) (Status, error) {
	p := paths(dir)
	s := Status{Dir: p.dir(), ClientDir: p.client()}
	st, err := loadState(p)
	if errors.Is(err, errNoState) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	s.State = &st
	s.Provider = st.provider()
	b := newBackend(s.Provider, p, nil)
	s.Process, s.Running = b.running()
	s.Shell = b.shell()
	if !s.Running {
		return s, nil
	}
	h := checkHealth(ctx, st, p.client())
	s.Health = &h
	ectx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if out, err := b.exec(ectx, guestIdleCommand+" status"); err == nil {
		s.Activity = strings.TrimSpace(string(out))
	} else {
		s.Activity = "unknown: " + err.Error()
	}
	return s, nil
}

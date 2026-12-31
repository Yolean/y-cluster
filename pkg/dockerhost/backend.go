package dockerhost

import (
	"context"

	"go.uber.org/zap"

	"github.com/Yolean/y-cluster/pkg/provision/config"
)

// The guest's providers: where it runs. Everything clients see, and the
// guest's lifecycle, is the same for both.
const (
	// ProviderQEMU is a KVM guest on a tap device root prepared.
	ProviderQEMU = config.ProviderQEMU
	// ProviderApplecontainer is a container on Apple's container tool,
	// which is a VM of its own.
	ProviderApplecontainer = config.ProviderApplecontainer
)

// backend is what a provider does for the guest of one state directory.
type backend interface {
	// ready returns an error when the host cannot run any guest right
	// now, for a reason that says nothing about an existing one.
	ready(ctx context.Context) error
	// prepare checks the host and gets what boot needs. An existing guest
	// still runs.
	prepare(ctx context.Context, opts Options) (ImageState, error)
	// boot makes a new guest and returns when its first boot is over or
	// waitHealthy can tell.
	boot(ctx context.Context, cfg Config, tls tlsMaterial, limits reaperLimits) error
	// start boots a stopped guest from its disk.
	start(ctx context.Context) error
	// running says whether the guest runs, and as what on the host.
	running() (string, bool)
	// exec runs a shell command in the guest as root.
	exec(ctx context.Context, command string) ([]byte, error)
	// console returns the guest's boot output, for a failed provision.
	console() []byte
	// teardown removes the guest and its disk. Idempotent.
	teardown() error
	// shell is the command line that opens a shell in the guest.
	shell() string
	// unreachableHint is what to check when a running guest does not
	// answer, or empty.
	unreachableHint() string
}

// newBackend is a variable so tests can do without a VM.
var newBackend = func(provider string, p paths, logger *zap.Logger) backend {
	if logger == nil {
		logger = zap.NewNop()
	}
	if provider == ProviderApplecontainer {
		return &appleBackend{p: p, name: appleName(p), logger: logger}
	}
	return &qemuBackend{p: p, logger: logger}
}

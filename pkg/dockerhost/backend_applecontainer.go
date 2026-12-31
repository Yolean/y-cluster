package dockerhost

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/Yolean/y-cluster/pkg/applecontainerexec"
	"github.com/Yolean/y-cluster/pkg/cache"
	"github.com/Yolean/y-cluster/pkg/provision/applecontainer"
)

// appleBackend runs the guest as one container on Apple's container
// tool. Docker's dind image is the root filesystem; the image store and
// the build cache are on a volume; the network is the guest's own, where
// it has a fixed address besides the one vmnet hands out on each start.
type appleBackend struct {
	p      paths
	name   string
	logger *zap.Logger

	// Set by prepare for boot.
	helper   []byte
	buildkit string // the verified archive
}

const (
	// guestReadyFile is made when everything guestFiles lists is in place.
	// A container that has not started cannot be copied into, so its
	// first start waits for it.
	guestReadyFile = "/etc/y-cluster-dockerhost/ready"
	guestBoot      = "/usr/local/sbin/y-cluster-dockerhost-boot"

	// docker-init is tini, in the dind image. -g passes the stop signal
	// to buildkitd too.
	appleEntrypoint = "while [ ! -e " + guestReadyFile + " ]; do sleep 0.1; done; exec docker-init -g -- " + guestBoot

	// appleStateQueryTimeout bounds the question `dockerhost env` asks
	// from shell profiles.
	appleStateQueryTimeout = 5 * time.Second
)

// appleName names the container and its network. There is one dockerhost
// per machine; the suffix keeps the tests' state directories apart from it.
func appleName(p paths) string {
	const name = "y-cluster-dockerhost"
	if isDefaultDir(p) {
		return name
	}
	sum := sha256.Sum256([]byte(p.dir()))
	return name + "-" + hex.EncodeToString(sum[:4])
}

func (b *appleBackend) volume() string { return b.name + "-data" }

func (b *appleBackend) ready(context.Context) error { return applecontainer.CheckPrerequisites() }

func (b *appleBackend) prepare(ctx context.Context, opts Options) (ImageState, error) {
	if err := applecontainer.CheckPrerequisites(); err != nil {
		return ImageState{}, err
	}
	helper, err := remoteOnlyHelper("arm64")
	if err != nil {
		return ImageState{}, err
	}
	b.helper = helper
	dir, prune := opts.ImageDir, false
	if dir == "" {
		dir, prune = b.p.images(), true
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ImageState{}, err
	}
	b.buildkit = filepath.Join(dir, "buildkit-"+BuildKitVersion+".linux-arm64.tar.gz")
	if err := cache.VerifySHA256(b.buildkit, buildkitSHA256ARM64); err != nil {
		b.logger.Info("downloading BuildKit", zap.String("url", buildkitURLARM64))
		if err := cache.DownloadSHA256(ctx, buildkitURLARM64, b.buildkit, buildkitSHA256ARM64); err != nil {
			return ImageState{}, fmt.Errorf("download BuildKit: %w", err)
		}
	}
	if prune {
		old, _ := filepath.Glob(filepath.Join(dir, "buildkit-*.tar.gz"))
		for _, f := range old {
			if f != b.buildkit {
				_ = os.Remove(f)
			}
		}
	}
	if out, err := applecontainerexec.Run(ctx, nil, "image", "pull", "--progress", "none", dindImage); err != nil {
		return ImageState{}, fmt.Errorf("pull %s: %s: %w", dindImage, strings.TrimSpace(string(out)), err)
	}
	return ImageState{SHA256: dindSHA256, URL: dindImage}, nil
}

// appleRunArgs is the `container run` argv.
func appleRunArgs(cfg Config, name, volume string) []string {
	return []string{
		"run", "--detach", "--progress", "none",
		"--name", name,
		"--network", name,
		"--cpus", strconv.Itoa(cfg.CPUs),
		"--memory", strconv.Itoa(cfg.MemoryMB) + "M",
		// amd64 images run under Rosetta.
		"--rosetta",
		// docker's --privileged, which this runtime does not have. The VM
		// is the boundary.
		"--cap-add", "ALL",
		"--read-only-path", "NONE",
		"--masked-path", "NONE",
		"--tmpfs", "/run",
		"--tmpfs", "/tmp",
		"--volume", volume + ":/var/lib/docker",
		"--entrypoint", "/bin/sh",
		dindImage, "-c", appleEntrypoint,
	}
}

func (b *appleBackend) boot(ctx context.Context, cfg Config, tls tlsMaterial, limits reaperLimits) error {
	files, err := appleGuestFiles(cfg.endpoint().Address.String(), tls, limits, b.helper)
	if err != nil {
		return err
	}
	prefix, err := netip.ParsePrefix(cfg.Network.GuestAddress)
	if err != nil {
		return err
	}
	// Left behind when the state directory was removed without a teardown.
	if err := b.teardown(); err != nil {
		return err
	}
	if err := applecontainerexec.NetworkCreate(ctx, b.name, prefix.Masked().String()); err != nil {
		return fmt.Errorf("create network %s (network.guestAddress in the configuration chooses another subnet): %w", prefix.Masked(), err)
	}
	if err := applecontainerexec.VolumeCreate(ctx, b.volume(), cfg.DiskSize); err != nil {
		return fmt.Errorf("create volume: %w", err)
	}
	if out, err := applecontainerexec.Run(ctx, nil, appleRunArgs(cfg, b.name, b.volume())...); err != nil {
		return fmt.Errorf("run: %s: %w", strings.TrimSpace(string(out)), err)
	}
	buildkit, err := os.Open(b.buildkit)
	if err != nil {
		return err
	}
	defer func() { _ = buildkit.Close() }()
	if err := b.pipe(ctx, buildkit, "tar -xzf - -C /usr/local bin/buildkitd bin/buildctl bin/buildkit-runc"); err != nil {
		return fmt.Errorf("copy BuildKit into the guest: %w", err)
	}
	payload, err := tarGuestFiles(files)
	if err != nil {
		return err
	}
	if err := b.pipe(ctx, bytes.NewReader(payload), "tar -xf - -C / && touch "+guestReadyFile); err != nil {
		return fmt.Errorf("copy the guest definition into the guest: %w", err)
	}
	return nil
}

// tarGuestFiles packs files, root's, for tar -C / in the guest.
func tarGuestFiles(files []guestFile) ([]byte, error) {
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, f := range files {
		mode, err := strconv.ParseInt(f.perm, 8, 64)
		if err != nil {
			return nil, fmt.Errorf("%s: mode %q: %w", f.path, f.perm, err)
		}
		if err := w.WriteHeader(&tar.Header{Name: strings.TrimPrefix(f.path, "/"), Mode: mode, Size: int64(len(f.content)), ModTime: nowFunc()}); err != nil {
			return nil, err
		}
		if _, err := w.Write(f.content); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (b *appleBackend) pipe(ctx context.Context, stdin io.Reader, command string) error {
	var out bytes.Buffer
	if err := applecontainerexec.Exec(ctx, b.name, []string{"sh", "-c", command}, stdin, &out, &out); err != nil {
		return fmt.Errorf("%s: %w", strings.TrimSpace(out.String()), err)
	}
	return nil
}

func (b *appleBackend) start(ctx context.Context) error {
	return applecontainerexec.Start(ctx, b.name)
}

func (b *appleBackend) running() (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), appleStateQueryTimeout)
	defer cancel()
	ok, err := applecontainerexec.IsRunning(ctx, b.name)
	if err != nil || !ok {
		return "", false
	}
	return "container " + b.name, true
}

func (b *appleBackend) exec(ctx context.Context, command string) ([]byte, error) {
	var out bytes.Buffer
	err := applecontainerexec.Exec(ctx, b.name, []string{"sh", "-c", command}, nil, &out, &out)
	return out.Bytes(), err
}

func (b *appleBackend) console() []byte {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, _ := applecontainerexec.Logs(ctx, b.name, 500)
	return out
}

func (b *appleBackend) teardown() error {
	if _, err := exec.LookPath(applecontainerexec.Binary); err != nil {
		b.logger.Info("no container tool on this machine, so no guest to remove")
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	for _, rm := range []func() error{
		func() error { return applecontainerexec.Delete(ctx, b.name) },
		func() error { return applecontainerexec.VolumeRemove(ctx, b.volume()) },
		func() error { return applecontainerexec.NetworkRemove(ctx, b.name) },
	} {
		if err := rm(); err != nil && !errors.Is(err, applecontainerexec.ErrNotFound) {
			return err
		}
	}
	return nil
}

func (b *appleBackend) shell() string {
	return applecontainerexec.Binary + " exec -it " + b.name + " sh"
}

func (b *appleBackend) unreachableHint() string {
	return "clients connect to the guest's own address: if macOS asked whether the app you run this from (a terminal, an IDE) may find devices on local networks, it needs Allow (System Settings > Privacy & Security > Local Network)"
}

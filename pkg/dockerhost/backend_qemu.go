package dockerhost

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/Yolean/y-cluster/pkg/provision/qemu"
)

// cloudInitTimeout bounds the first boot: package installs and two
// downloads.
const cloudInitTimeout = 15 * time.Minute

// qemuBackend runs the guest as a VM of the qemu provider.
type qemuBackend struct {
	p      paths
	logger *zap.Logger

	// Set by prepare for boot.
	helper   []byte
	image    qemu.VerifiedCloudImage
	pruneDir string
}

func (b *qemuBackend) ready(context.Context) error { return nil }

func (b *qemuBackend) prepare(ctx context.Context, opts Options) (ImageState, error) {
	if err := qemu.CheckPrerequisites(); err != nil {
		return ImageState{}, err
	}
	helper, err := remoteOnlyHelper("amd64")
	if err != nil {
		return ImageState{}, err
	}
	b.helper = helper
	imageDir := opts.ImageDir
	if imageDir == "" {
		imageDir = b.p.images()
		b.pruneDir = imageDir
	}
	img, err := qemu.EnsureVerifiedCloudImage(ctx, imageDir, b.logger)
	if err != nil {
		return ImageState{}, err
	}
	b.image = img
	return ImageState{SHA256: img.SHA256, URL: img.URL, SignedBy: img.SignedBy, SignedAt: img.SignedAt}, nil
}

func (b *qemuBackend) boot(ctx context.Context, cfg Config, tls tlsMaterial, limits reaperLimits) error {
	qcfg, err := cfg.qemuConfig(b.p.vm())
	if err != nil {
		return err
	}
	spec, err := guestSpec(b.image.Path, tls, limits, b.helper)
	if err != nil {
		return err
	}
	if _, err := qemu.ProvisionGuest(ctx, qcfg, spec, b.logger); err != nil {
		return err
	}
	if err := b.waitCloudInit(ctx); err != nil {
		return err
	}
	if err := qemu.RemoveGuestUserData(b.p.vm(), guestName); err != nil {
		b.logger.Warn("could not remove the guest's user-data", zap.Error(err))
	}
	if b.pruneDir != "" {
		if removed, err := qemu.PruneCloudImages(b.pruneDir, b.image.Path); err != nil {
			b.logger.Warn("could not prune old cloud images", zap.Error(err))
		} else if len(removed) > 0 {
			b.logger.Info("pruned old cloud images", zap.Strings("removed", removed))
		}
	}
	return nil
}

// waitCloudInit polls cloud-init in the guest until the first boot is
// over. An error carries the end of the setup output.
func (b *qemuBackend) waitCloudInit(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, cloudInitTimeout)
	defer cancel()
	b.logger.Info("waiting for the guest's first boot (cloud-init: dockerd, buildkitd)", zap.Duration("timeout", cloudInitTimeout))
	start := time.Now()
	last := ""
	for {
		out, err := b.exec(ctx, "cloud-init status")
		if err == nil || len(out) > 0 {
			last = strings.TrimSpace(string(out))
		}
		switch {
		case strings.Contains(last, "status: done"):
			b.logger.Info("first boot done", zap.Duration("took", time.Since(start).Round(time.Second)))
			return nil
		case strings.Contains(last, "status: error"):
			tail, _ := b.exec(context.Background(), "tail -n 60 /var/log/cloud-init-output.log")
			return fmt.Errorf("the guest's first boot failed (cloud-init %s); end of its output:\n%s", last, tail)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the guest's first boot did not finish within %s (cloud-init %q)", cloudInitTimeout, last)
		case <-time.After(5 * time.Second):
		}
	}
}

func (b *qemuBackend) start(ctx context.Context) error {
	_, err := qemu.StartGuest(ctx, b.p.vm(), guestName, b.logger)
	return err
}

func (b *qemuBackend) running() (string, bool) {
	pid, ok := qemu.GuestPID(b.p.vm(), guestName)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("qemu pid %d", pid), true
}

func (b *qemuBackend) exec(ctx context.Context, command string) ([]byte, error) {
	return qemu.GuestExec(ctx, b.p.vm(), guestName, "sudo "+command)
}

func (b *qemuBackend) console() []byte {
	data, _ := os.ReadFile(filepath.Join(b.p.vm(), guestName+"-console.log"))
	return data
}

func (b *qemuBackend) teardown() error {
	// A graceful poweroff over ssh, signals when that fails, then every
	// file of the VM.
	if err := qemu.TeardownConfig(qemu.Config{Name: guestName, CacheDir: b.p.vm()}, false, b.logger); err != nil {
		return err
	}
	_ = os.Remove(b.p.vm()) // only when empty
	return nil
}

func (b *qemuBackend) shell() string {
	cfg, err := qemu.GuestConfig(b.p.vm(), guestName)
	if err != nil {
		return ""
	}
	return cfg.SSHCommand()
}

func (b *qemuBackend) unreachableHint() string { return "" }

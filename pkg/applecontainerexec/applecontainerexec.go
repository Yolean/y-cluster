// Package applecontainerexec wraps the `container` CLI of Apple's
// container tool (github.com/apple/container) so packages that talk
// to a container it runs (the applecontainer provisioner, the
// runtime cluster discovery + ctr/crictl routing) share one
// implementation rather than re-spelling the shellouts.
//
// Sibling to pkg/dockerexec and pkg/multipassexec. The tool has no
// client library, only the CLI and the XPC services behind it.
package applecontainerexec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Binary is the CLI's name on PATH.
const Binary = "container"

// SystemStartCommand is what an operator runs when the services
// behind the CLI are down. y-cluster does not run it: the first
// start may ask to install a kernel.
const SystemStartCommand = "container system start"

// Run invokes `container <args...>` with the given stdin (nil ok)
// and returns combined stdout+stderr. Errors carry the captured
// output verbatim so the operator sees the CLI's diagnostic.
func Run(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	return run(ctx, stdin, nil, args...)
}

// RunWithEnv is Run with env added to the CLI's environment. A
// `-e NAME` argument without a value has the CLI copy NAME from
// there, which keeps the value out of args and so out of errors.
func RunWithEnv(ctx context.Context, env []string, args ...string) ([]byte, error) {
	return run(ctx, nil, env, args...)
}

func run(ctx context.Context, stdin io.Reader, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, Binary, args...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return buf.Bytes(), fmt.Errorf("%s %s: %w", Binary, strings.Join(args, " "), err)
	}
	return buf.Bytes(), nil
}

// execArgs is the `container exec` argv. -i only when there is
// input: it is what makes the CLI forward stdin at all.
func execArgs(name string, argv []string, interactive bool) []string {
	args := []string{"exec"}
	if interactive {
		args = append(args, "-i")
	}
	args = append(args, name)
	return append(args, argv...)
}

// Exec runs argv inside the named container with stdin/stdout/stderr
// passthrough. The remote exit status is the CLI's, so a non-zero
// exit surfaces as *exec.ExitError.
func Exec(ctx context.Context, name string, argv []string, stdin io.Reader, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, Binary, execArgs(name, argv, stdin != nil)...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	var stdinPipe io.WriteCloser
	if stdin != nil {
		var err error
		if stdinPipe, err = cmd.StdinPipe(); err != nil {
			return err
		}
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%s exec %s: %w", Binary, name, err)
	}
	if stdinPipe != nil {
		// Not waited for, as in dockerexec.Exec: a process that exits
		// without reading its input must not leave Exec blocked in a
		// Read on the caller's reader. Wait closes the pipe.
		go func() {
			_, _ = io.Copy(stdinPipe, stdin)
			_ = stdinPipe.Close()
		}()
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("%s exec %s: %w", Binary, name, err)
	}
	return nil
}

// ErrNotFound is returned when the named container is absent, so
// teardown and preflight can treat that as a normal state.
var ErrNotFound = errors.New("applecontainer: not found")

// isNotFoundOutput recognises the CLI's "no such container":
// `inspect` prints "container not found: <name>", stop and delete
// `notFound: "container with ID <name> not found"`.
func isNotFoundOutput(out []byte) bool {
	s := strings.ToLower(string(out))
	return strings.Contains(s, "not found") || strings.Contains(s, "notfound")
}

// State returns the container's state as the CLI reports it
// ("running", "stopped"), or ErrNotFound.
func State(ctx context.Context, name string) (string, error) {
	out, err := Run(ctx, nil, "inspect", name)
	if err != nil {
		if isNotFoundOutput(out) {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("%s: %w", strings.TrimSpace(string(out)), err)
	}
	return parseState(out, name)
}

// parseState reads the state out of `container inspect` JSON.
// Status is an object with a state field in 1.7; earlier releases
// printed a bare string, which is accepted too.
func parseState(out []byte, name string) (string, error) {
	var docs []struct {
		ID     string          `json:"id"`
		Status json.RawMessage `json:"status"`
	}
	if err := json.Unmarshal(out, &docs); err != nil {
		return "", fmt.Errorf("parse %s inspect %s: %w (output: %s)", Binary, name, err, out)
	}
	for _, d := range docs {
		if d.ID != name {
			continue
		}
		var s string
		if json.Unmarshal(d.Status, &s) == nil {
			return s, nil
		}
		var obj struct {
			State string `json:"state"`
		}
		if err := json.Unmarshal(d.Status, &obj); err != nil {
			return "", fmt.Errorf("parse %s inspect %s status: %w", Binary, name, err)
		}
		return obj.State, nil
	}
	return "", ErrNotFound
}

// IsRunning reports whether the named container exists and runs.
func IsRunning(ctx context.Context, name string) (bool, error) {
	state, err := State(ctx, name)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return strings.EqualFold(state, "running"), nil
}

// Exists reports whether a container of that name exists, in any
// state.
func Exists(ctx context.Context, name string) (bool, error) {
	_, err := State(ctx, name)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// stopArgs is the `container stop` argv; timeoutSecs is the grace
// between the stop signal and the kill.
func stopArgs(name string, timeoutSecs int) []string {
	return []string{"stop", "--time", strconv.Itoa(timeoutSecs), name}
}

// Stop wraps `container stop`. ErrNotFound for a missing container.
func Stop(ctx context.Context, name string, timeoutSecs int) error {
	out, err := Run(ctx, nil, stopArgs(name, timeoutSecs)...)
	if err != nil {
		if isNotFoundOutput(out) {
			return ErrNotFound
		}
		return fmt.Errorf("%s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

// Start wraps `container start`.
func Start(ctx context.Context, name string) error {
	out, err := Run(ctx, nil, "start", name)
	if err != nil {
		if isNotFoundOutput(out) {
			return ErrNotFound
		}
		return fmt.Errorf("%s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

// Delete wraps `container delete --force`, which stops a running
// container first. ErrNotFound for a missing container.
func Delete(ctx context.Context, name string) error {
	out, err := Run(ctx, nil, "delete", "--force", name)
	if err != nil {
		if isNotFoundOutput(out) {
			return ErrNotFound
		}
		return fmt.Errorf("%s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

// VolumeCreate wraps `container volume create -s <size> <name>`.
func VolumeCreate(ctx context.Context, name, size string) error {
	out, err := Run(ctx, nil, "volume", "create", "-s", size, name)
	if err != nil {
		return fmt.Errorf("%s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

// VolumeDelete wraps `container volume delete <name>`. The CLI says
// the same thing for a missing volume as for one in use, so callers
// that remove best-effort ignore the error.
func VolumeDelete(ctx context.Context, name string) error {
	out, err := Run(ctx, nil, "volume", "delete", name)
	if err != nil {
		return fmt.Errorf("%s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

// Logs returns the last n lines of the container's output.
func Logs(ctx context.Context, name string, n int) ([]byte, error) {
	return Run(ctx, nil, "logs", "-n", strconv.Itoa(n), name)
}

// SystemStatus returns nil when the CLI is on PATH and the services
// behind it answer. The error names the command that starts them.
func SystemStatus(ctx context.Context) error {
	if _, err := exec.LookPath(Binary); err != nil {
		return fmt.Errorf("missing %s CLI: install Apple's container tool from https://github.com/apple/container/releases (macOS 26)", Binary)
	}
	out, err := Run(ctx, nil, "system", "status")
	if err != nil {
		return fmt.Errorf("%s services are not running (%s); start them with: %s", Binary, strings.TrimSpace(string(out)), SystemStartCommand)
	}
	return nil
}

// Reachable reports whether SystemStatus succeeds within timeout.
// Short-circuits when the binary isn't on PATH so callers don't pay
// the round-trip on hosts without the tool.
func Reachable(timeout time.Duration) bool {
	if _, err := exec.LookPath(Binary); err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return SystemStatus(ctx) == nil
}

// NetworkCreate wraps `container network create --subnet <cidr> <name>`:
// a NAT network whose containers the Mac reaches at their own addresses.
func NetworkCreate(ctx context.Context, name, subnet string) error {
	out, err := Run(ctx, nil, "network", "create", "--subnet", subnet, name)
	if err != nil {
		return fmt.Errorf("%s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

// NetworkRemove deletes a network, ErrNotFound when there is none.
func NetworkRemove(ctx context.Context, name string) error { return remove(ctx, "network", name) }

// VolumeRemove is VolumeDelete that tells a missing volume, ErrNotFound,
// from one it could not delete.
func VolumeRemove(ctx context.Context, name string) error { return remove(ctx, "volume", name) }

// remove asks first: delete says the same for a missing object as for
// one in use.
func remove(ctx context.Context, kind, name string) error {
	if out, err := Run(ctx, nil, kind, "inspect", name); err != nil {
		if isNotFoundOutput(out) {
			return ErrNotFound
		}
		return fmt.Errorf("%s: %w", strings.TrimSpace(string(out)), err)
	}
	if out, err := Run(ctx, nil, kind, "delete", name); err != nil {
		return fmt.Errorf("%s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

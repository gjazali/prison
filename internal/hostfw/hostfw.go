// Package hostfw manages the host firewall for IP-bridged box networks.
// On Linux it uses an nftables table and a systemd unit. On macOS, boxes use
// virtio-vsock with no host IP interface, so no host packet filter is needed.
package hostfw

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Spec describes the box network.
type Spec struct {
	SubnetV4   string
	BrokerPort int
}

func (spec Spec) validate() error {
	trimmed := strings.TrimSpace(spec.SubnetV4)
	if trimmed == "" {
		return errors.New(
			"the box network has no IPv4 subnet. Run `prison up` first")
	}
	prefix, err := netip.ParsePrefix(trimmed)
	if err != nil || !prefix.Addr().Is4() || prefix.Bits() == 0 {
		return fmt.Errorf(
			"box network subnet %q is not a valid IPv4 CIDR", spec.SubnetV4)
	}
	if spec.BrokerPort < 1 || spec.BrokerPort > 65535 {
		return fmt.Errorf("broker port %d is not between 1 and 65535",
			spec.BrokerPort)
	}
	return nil
}

func (spec Spec) canonicalSubnetV4() string {
	prefix, err := netip.ParsePrefix(strings.TrimSpace(spec.SubnetV4))
	if err != nil || !prefix.Addr().Is4() {
		return strings.TrimSpace(spec.SubnetV4)
	}
	return prefix.Masked().String()
}

type Runner func(ctx context.Context, name string, args ...string) (string, error)

func SystemRunner(ctx context.Context, name string, args ...string) (string, error) {
	output, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return string(output), fmt.Errorf("%s: %w", name, err)
	}
	return string(output), nil
}

type State string

// StateStale covers any partial or mismatched install.
const (
	StateInstalled   State = "installed"
	StateMissing     State = "missing"
	StateStale       State = "stale"
	StateUnsupported State = "unsupported"
)

func writeStagedFile(stagingDir, name, content string) (string, error) {
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		return "", fmt.Errorf("cannot create %s: %w", stagingDir, err)
	}
	path := filepath.Join(stagingDir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return "", fmt.Errorf("cannot write %s: %w", path, err)
	}
	return path, nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func Rules(spec Spec) string {
	if runtime.GOOS == "linux" {
		return nftRules(spec)
	}
	return ""
}

// OpenPorts returns the host ports that a box can reach.
func OpenPorts(spec Spec) []int {
	if runtime.GOOS == "linux" {
		return []int{spec.BrokerPort, nfsPort}
	}
	return nil
}

func FormatPorts(ports []int) string {
	if len(ports) == 0 {
		return "no ports"
	}
	words := make([]string, 0, len(ports))
	for _, port := range ports {
		words = append(words, strconv.Itoa(port))
	}
	if len(words) == 1 {
		return "port " + words[0]
	}
	return "ports " + strings.Join(words[:len(words)-1], ", ") + " and " +
		words[len(words)-1]
}

// ReadCommand returns the command that shows the loaded rules.
func ReadCommand() string {
	if runtime.GOOS == "linux" {
		return nftReadCommand()
	}
	return ""
}

func Describe() []string {
	if runtime.GOOS == "linux" {
		return nftDescribe()
	}
	return nil
}

func isSupportedOperatingSystem() bool {
	return runtime.GOOS == "linux"
}

func unsupportedError() error {
	return fmt.Errorf("no firewall rules for %s", runtime.GOOS)
}

func Status(ctx context.Context, spec Spec, run Runner) (State, error) {
	if !isSupportedOperatingSystem() {
		return StateUnsupported, nil
	}
	if err := spec.validate(); err != nil {
		return StateMissing, err
	}
	return nftStatus(ctx, spec, nftSystemPaths(), run)
}

func Install(ctx context.Context, spec Spec, stagingDir string, run Runner) error {
	if !isSupportedOperatingSystem() {
		return unsupportedError()
	}
	if err := spec.validate(); err != nil {
		return err
	}
	return nftInstall(ctx, spec, stagingDir, nftSystemPaths(), run)
}

func Remove(ctx context.Context, run Runner) error {
	if !isSupportedOperatingSystem() {
		return unsupportedError()
	}
	return nftRemove(ctx, nftSystemPaths(), run)
}

func runRemoval(ctx context.Context, run Runner, absentText string,
	command ...string) error {
	output, err := run(ctx, command[0], command[1:]...)
	if err == nil ||
		(absentText != "" && strings.Contains(output, absentText)) {
		return nil
	}
	return fmt.Errorf("`%s` failed: %w: %s", strings.Join(command, " "),
		err, strings.TrimSpace(output))
}

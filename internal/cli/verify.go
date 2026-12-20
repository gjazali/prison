package cli

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"prison/internal/hostfw"
	"prison/internal/session"
	"prison/internal/ui"
)

func init() {
	registerGroup(addVerifyCommand)
}

func addVerifyCommand(root *cobra.Command) {
	var boxArgument string
	command := &cobra.Command{
		Use:   "verify",
		Short: "make sure that this box is isolated",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runVerify(command, boxArgument)
		},
	}
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	root.AddCommand(command)
}

func runVerify(command *cobra.Command, boxArgument string) error {
	ctx, cancel := commandContext()
	defer cancel()
	current, err := openSessionForCommand(command, boxArgument)
	if err != nil {
		return err
	}
	if err := current.Isolator.Require(ctx); err != nil {
		return err
	}
	if err := current.RequireRunning(ctx); err != nil {
		return err
	}
	out := command.OutOrStdout()
	ui.Progress("testing %s", current.BoxName)

	verification := &isolationVerification{out: out}
	checkSessionUserIsNotRoot(ctx, current, verification)
	checkWorkspaceIsTheProject(ctx, current, verification)
	checkGitHooksAreReadOnly(ctx, current, verification)
	checkGitConfigIsReadOnly(ctx, current, verification)
	checkHostFilesystemIsNotVisible(ctx, current, verification)
	checkDirectEgressIsRefused(ctx, current, verification)
	checkBrokerIsReachable(ctx, current, verification)
	checkHostFirewallIsInstalled(ctx, current, verification)
	checkFirewallRulesAreOutOfReach(ctx, current, verification)
	checkPublishedPortsAreLoopbackOnly(current, verification)
	checkShadowedDirectoriesAreIsolated(ctx, current, verification)

	fmt.Fprintln(out)
	if verification.failures == 0 {
		ui.Progress("the box is isolated")
		return nil
	}
	return ui.Exit(1, "%d isolation tests failed", verification.failures)
}

type isolationVerification struct {
	out      io.Writer
	failures int
}

func (verification *isolationVerification) pass(
	property, format string, arguments ...any,
) {
	verification.report("PASS", property, format, arguments...)
}

func (verification *isolationVerification) fail(
	property, format string, arguments ...any,
) {
	verification.failures++
	verification.report("FAIL", property, format, arguments...)
}

func (verification *isolationVerification) skip(
	property, format string, arguments ...any,
) {
	verification.report("SKIP", property, format, arguments...)
}

func (verification *isolationVerification) report(
	outcome, property, format string, arguments ...any,
) {
	fmt.Fprintf(verification.out, "  %s  %-20s %s\n",
		outcome, property, fmt.Sprintf(format, arguments...))
}

func checkSessionUserIsNotRoot(ctx context.Context,
	current *session.Session, verification *isolationVerification) {
	status, output, err := current.RunQuiet(ctx, "id", "-u")
	if err != nil {
		verification.fail("session user",
			"cannot run a command in the box: %v", err)
		return
	}
	if status != 0 {
		verification.fail("session user",
			"cannot get the user ID: %s", firstLineOfOutput(output))
		return
	}
	identifier := strings.TrimSpace(output)
	if identifier == "0" {
		verification.fail("session user",
			"the session user is root")
		return
	}
	verification.pass("session user", "uid %s", identifier)
}

func checkWorkspaceIsTheProject(ctx context.Context,
	current *session.Session, verification *isolationVerification) {
	if current.IsHostlessMode() {
		checkWorkspaceIsIsolatedDisk(ctx, current, verification)
		return
	}
	guestFile := session.WorkspaceDir + "/" + verifyMarkerName()
	status, output, err := runInBoxShell(ctx, current,
		"touch "+quoteForBoxShell(guestFile)+" && rm -f "+
			quoteForBoxShell(guestFile))
	if err != nil || status != 0 {
		verification.fail("project mount",
			"%s is not writable: %s",
			session.WorkspaceDir, firstLineOfOutput(output))
		return
	}

	hostFile := filepath.Join(current.Directory, verifyMarkerName())
	if err := os.WriteFile(hostFile, nil, 0o600); err != nil {
		verification.skip("project mount",
			"%s is writable, but cannot write to %s: %v",
			session.WorkspaceDir, current.Directory, err)
		return
	}
	defer os.Remove(hostFile)
	status, _, err = runInBoxShell(ctx, current,
		"test -e "+quoteForBoxShell(guestFile))
	if err != nil || status != 0 {
		verification.fail("project mount",
			"%s is not %s",
			session.WorkspaceDir, current.Directory)
		return
	}
	verification.pass("project mount", "%s is writable and is %s",
		session.WorkspaceDir, current.Directory)
}

func checkWorkspaceIsIsolatedDisk(ctx context.Context,
	current *session.Session, verification *isolationVerification) {
	guestFile := session.WorkspaceDir + "/" + verifyMarkerName()
	status, output, err := runInBoxShell(ctx, current,
		"touch "+quoteForBoxShell(guestFile)+" && rm -f "+
			quoteForBoxShell(guestFile))
	if err != nil || status != 0 {
		verification.fail("workspace disk",
			"%s is not writable: %s",
			session.WorkspaceDir, firstLineOfOutput(output))
		return
	}
	status, mountsOutput, err := current.RunQuiet(ctx, "cat", "/proc/mounts")
	if err != nil || status != 0 {
		verification.fail("workspace disk",
			"cannot read /proc/mounts: %s", firstLineOfOutput(mountsOutput))
		return
	}
	fsType, options, found := parseProcMount(mountsOutput, session.WorkspaceDir)
	if !found {
		verification.fail("workspace disk",
			"%s is not mounted", session.WorkspaceDir)
		return
	}
	if fsType != "ext4" {
		verification.fail("workspace disk",
			"%s uses %s filesystem. It must use ext4",
			session.WorkspaceDir, fsType)
		return
	}
	if !slices.Contains(options, "nosuid") || !slices.Contains(options, "nodev") {
		verification.fail("workspace disk",
			"%s is missing nosuid or nodev (%s)",
			session.WorkspaceDir, strings.Join(options, ","))
		return
	}
	verification.pass("workspace disk",
		"%s is writable ext4 (nosuid, nodev)", session.WorkspaceDir)
}

func parseProcMount(content, target string) (string, []string, bool) {
	var fsType string
	var options []string
	found := false
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[1] != target {
			continue
		}
		fsType = fields[2]
		options = strings.Split(fields[3], ",")
		found = true
	}
	return fsType, options, found
}

func checkGitHooksAreReadOnly(ctx context.Context,
	current *session.Session, verification *isolationVerification) {
	if current.IsHostlessMode() {
		verification.skip("git hooks", "workspace is an isolated box disk")
		return
	}
	if !directoryIsPresent(filepath.Join(current.Directory, ".git", "hooks")) {
		verification.skip("git hooks",
			"this project has no git hooks")
		return
	}
	guestFile := session.WorkspaceDir + "/.git/hooks/" + verifyMarkerName()
	quoted := quoteForBoxShell(guestFile)
	status, _, err := runInBoxShell(ctx, current, "touch "+quoted)
	if err == nil && status == 0 {
		runInBoxShell(ctx, current, "rm -f "+quoted)
		verification.fail("git hooks",
			"writable from the box")
		return
	}
	if !sudoIsGrantedInBox(current) {
		verification.pass("git hooks", "read-only from the box")
		return
	}
	status, _, err = runInBoxShell(ctx, current, "sudo -n touch "+quoted)
	if err == nil && status == 0 {
		runInBoxShell(ctx, current, "sudo -n rm -f "+quoted)
		verification.fail("git hooks",
			"writable by root in the box")
		return
	}
	verification.pass("git hooks", "read-only from the box, also for root")
}

func checkGitConfigIsReadOnly(ctx context.Context,
	current *session.Session, verification *isolationVerification) {
	if current.IsHostlessMode() {
		verification.skip("git config", "workspace is an isolated box disk")
		return
	}
	if !directoryIsPresent(filepath.Join(current.Directory, ".git")) {
		verification.skip("git config", "this project has no git directory")
		return
	}
	command := ": >> " + quoteForBoxShell(session.WorkspaceDir+"/.git/config")
	status, _, err := runInBoxShell(ctx, current, command)
	if err == nil && status == 0 {
		verification.fail("git config", "writable from the box")
		return
	}
	if !sudoIsGrantedInBox(current) {
		verification.pass("git config", "read-only from the box")
		return
	}
	status, _, err = runInBoxShell(ctx, current,
		"sudo -n sh -c "+quoteForBoxShell(command))
	if err == nil && status == 0 {
		verification.fail("git config", "writable by root in the box")
		return
	}
	verification.pass("git config", "read-only from the box, also for root")
}

func checkHostFilesystemIsNotVisible(ctx context.Context,
	current *session.Session, verification *isolationVerification) {
	if current.HomeDir == "" {
		verification.skip("host filesystem",
			"this host has no home directory")
		return
	}
	status, _, err := runInBoxShell(ctx, current,
		"test -e "+quoteForBoxShell(current.HomeDir))
	if err == nil && status == 0 {
		verification.fail("host filesystem", "%s exists inside the box",
			current.HomeDir)
		return
	}
	verification.pass("host filesystem", "%s is not in the box", current.HomeDir)
}

func checkDirectEgressIsRefused(ctx context.Context,
	current *session.Session, verification *isolationVerification) {
	status, output, err := runInBoxShell(ctx, current,
		"command -v curl >/dev/null || exit 99; "+
			"curl --max-time 3 --noproxy '*' https://1.1.1.1")
	if err != nil {
		verification.fail("direct egress",
			"cannot run the test in the box: %v", err)
		return
	}
	switch status {
	case 99:
		verification.skip("direct egress", "`curl` is not in the box")
	case 0:
		verification.fail("direct egress",
			"the box reached 1.1.1.1 without the broker: %s",
			firstLineOfOutput(output))
	default:
		verification.pass("direct egress", "refused")
	}
}

func checkBrokerIsReachable(ctx context.Context,
	current *session.Session, verification *isolationVerification) {
	status, output, err := current.RunQuiet(ctx, session.GuestBinary, "ready")
	if err != nil {
		verification.fail("broker",
			"cannot run the test in the box: %v", err)
		return
	}
	if status != 0 {
		verification.fail("broker",
			"the guest cannot reach the broker: %s",
			firstLineOfOutput(output))
		return
	}
	verification.pass("broker", "the guest can reach it")
}

func checkHostFirewallIsInstalled(ctx context.Context,
	current *session.Session, verification *isolationVerification) {
	network, err := current.Isolator.Network(ctx, current.Overrides.Network)
	if err != nil {
		verification.fail("host firewall",
			"cannot read the box network: %v", err)
		return
	}
	if network.Exists && network.SubnetV4 == "" {
		verification.pass("host firewall",
			"no host network interface (virtio-vsock)")
		return
	}
	spec := current.HostFirewallSpec(network)
	installed, err := hostfw.Status(
		ctx, spec, current.Root.Path, hostfw.SystemRunner)
	switch {
	case err != nil:
		verification.fail("host firewall",
			"cannot read the firewall: %v", err)
	case installed == hostfw.StateInstalled:
		verification.pass("host firewall",
			"a box can reach the host only on %s", portListText(hostfw.OpenPorts(spec)))
	case installed == hostfw.StateUnsupported:
		verification.skip("host firewall",
			"this host does not support the firewall rules")
	default:
		verification.fail("host firewall",
			"the rules are %s. Run `prison host firewall`", installed)
	}
}

func checkFirewallRulesAreOutOfReach(ctx context.Context,
	current *session.Session, verification *isolationVerification) {
	status, _, err := runInBoxShell(ctx, current,
		"command -v iptables >/dev/null || exit 99; iptables -F")
	if err != nil {
		verification.fail("in-box firewall",
			"cannot run the test in the box: %v", err)
		return
	}
	switch status {
	case 99:
		verification.skip("in-box firewall",
			"`iptables` is not in the box")
	case 0:
		verification.fail("in-box firewall",
			"the session user can flush the rules")
	default:
		verification.pass("in-box firewall", "the session user cannot change it")
	}
}

// checkPublishedPortsAreLoopbackOnly binds each port on the other host
// addresses. A failed bind means that the port is exposed there.
func checkPublishedPortsAreLoopbackOnly(current *session.Session,
	verification *isolationVerification) {
	ports := recordedHostPorts(current)
	if len(ports) == 0 {
		verification.skip("published ports", "this box publishes no ports")
		return
	}
	addresses := hostAddressesBeyondLoopback()
	if len(addresses) == 0 {
		verification.skip("published ports",
			"this host has only a loopback address")
		return
	}
	var held []string
	for _, port := range ports {
		for _, address := range addresses {
			target := net.JoinHostPort(address, strconv.Itoa(port))
			listener, err := net.Listen("tcp", target)
			if err != nil {
				held = append(held, target)
				continue
			}
			listener.Close()
		}
	}
	if len(held) > 0 {
		verification.fail("published ports",
			"exposed on %s", strings.Join(held, ", "))
		return
	}
	verification.pass("published ports", "%d on the loopback address only",
		len(ports))
}

func checkShadowedDirectoriesAreIsolated(ctx context.Context,
	current *session.Session, verification *isolationVerification) {
	paths := current.ShadowPaths()
	if len(paths) == 0 {
		verification.skip("shadowed paths", "none")
		return
	}
	checked := 0
	var leaked []string
	for _, path := range paths {
		guestFile := session.WorkspaceDir + "/" + path + "/" + verifyMarkerName()
		quoted := quoteForBoxShell(guestFile)
		status, _, err := runInBoxShell(ctx, current, "touch "+quoted)
		if err != nil || status != 0 {
			continue
		}
		checked++
		hostFile := filepath.Join(current.Directory, path, verifyMarkerName())
		if _, err := os.Lstat(hostFile); err == nil {
			leaked = append(leaked, path)
			os.Remove(hostFile)
		}
		runInBoxShell(ctx, current, "rm -f "+quoted)
	}
	switch {
	case checked == 0:
		verification.skip("shadowed paths",
			"cannot write to them in the box")
	case len(leaked) > 0:
		verification.fail("shadowed paths",
			"the host can see box files in %s",
			strings.Join(leaked, ", "))
	default:
		verification.pass("shadowed paths", "%d are isolated", checked)
	}
}

func runInBoxShell(ctx context.Context, current *session.Session,
	snippet string) (int, string, error) {
	return current.RunQuiet(ctx, "bash", "-c", snippet)
}

func recordedHostPorts(current *session.Session) []int {
	if current.Record == nil || current.Record.Box == nil {
		return nil
	}
	ports := make([]int, 0, len(current.Record.Box.Ports))
	for _, mapping := range current.Record.Box.Ports {
		ports = append(ports, mapping[0])
	}
	return ports
}

func hostAddressesBeyondLoopback() []string {
	interfaceAddresses, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var addresses []string
	for _, interfaceAddress := range interfaceAddresses {
		network, ok := interfaceAddress.(*net.IPNet)
		if !ok || network.IP.To4() == nil {
			continue
		}
		if network.IP.IsLoopback() || network.IP.IsLinkLocalUnicast() {
			continue
		}
		addresses = append(addresses, network.IP.String())
	}
	return addresses
}

func sudoIsGrantedInBox(current *session.Session) bool {
	return current.Record != nil && current.Record.Box != nil &&
		current.Record.Box.Sudo
}

func verifyMarkerName() string {
	return fmt.Sprintf(".prison-verify-%d", os.Getpid())
}

func quoteForBoxShell(text string) string {
	return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
}

func firstLineOfOutput(output string) string {
	for _, line := range strings.Split(output, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return "no output"
}

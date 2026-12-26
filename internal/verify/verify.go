// Package verify runs isolation checks against a running box.
package verify

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"prison/internal/hostfw"
	"prison/internal/session"
)

type Outcome string

const (
	OutcomePass Outcome = "PASS"
	OutcomeFail Outcome = "FAIL"
	OutcomeSkip Outcome = "SKIP"
)

type Result struct {
	Outcome  Outcome
	Property string
	Detail   string
}

type Report struct {
	Results  []Result
	Failures int
}

func Run(
	ctx context.Context, current *session.Session, onResult func(Result),
) Report {
	recorder := &resultRecorder{onResult: onResult}
	checkSessionUserIsNotRoot(ctx, current, recorder)
	checkWorkspaceIsTheProject(ctx, current, recorder)
	checkGitHooksAreReadOnly(ctx, current, recorder)
	checkGitConfigIsReadOnly(ctx, current, recorder)
	checkHostFilesystemIsNotVisible(ctx, current, recorder)
	checkDirectEgressIsRefused(ctx, current, recorder)
	checkBrokerIsReachable(ctx, current, recorder)
	checkHostFirewallIsInstalled(ctx, current, recorder)
	checkFirewallRulesAreOutOfReach(ctx, current, recorder)
	checkPublishedPortsAreLoopbackOnly(current, recorder)
	checkShadowedDirectoriesAreIsolated(ctx, current, recorder)
	return recorder.report
}

type resultRecorder struct {
	report   Report
	onResult func(Result)
}

func (r *resultRecorder) pass(property, format string, arguments ...any) {
	r.record(OutcomePass, property, format, arguments...)
}

func (r *resultRecorder) fail(property, format string, arguments ...any) {
	r.report.Failures++
	r.record(OutcomeFail, property, format, arguments...)
}

func (r *resultRecorder) skip(property, format string, arguments ...any) {
	r.record(OutcomeSkip, property, format, arguments...)
}

func (r *resultRecorder) record(
	outcome Outcome, property, format string, arguments ...any,
) {
	entry := Result{
		Outcome:  outcome,
		Property: property,
		Detail:   fmt.Sprintf(format, arguments...),
	}
	r.report.Results = append(r.report.Results, entry)
	if r.onResult != nil {
		r.onResult(entry)
	}
}

func checkSessionUserIsNotRoot(
	ctx context.Context, current *session.Session, recorder *resultRecorder,
) {
	status, output, err := current.RunQuiet(ctx, "id", "-u")
	if err != nil {
		recorder.fail("session user",
			"cannot run a command in the box: %v", err)
		return
	}
	if status != 0 {
		recorder.fail("session user",
			"cannot get the user ID: %s", firstLineOfOutput(output))
		return
	}
	identifier := strings.TrimSpace(output)
	if identifier == "0" {
		recorder.fail("session user", "the session user is root")
		return
	}
	recorder.pass("session user", "uid %s", identifier)
}

func checkWorkspaceIsTheProject(
	ctx context.Context, current *session.Session, recorder *resultRecorder,
) {
	if current.IsHostlessMode() {
		checkWorkspaceIsIsolatedDisk(ctx, current, recorder)
		return
	}
	guestFile := session.WorkspaceDir + "/" + verifyMarkerName()
	status, output, err := runInBoxShell(ctx, current,
		"touch "+quoteForBoxShell(guestFile)+" && rm -f "+
			quoteForBoxShell(guestFile))
	if err != nil || status != 0 {
		recorder.fail("project mount",
			"%s is not writable: %s",
			session.WorkspaceDir, firstLineOfOutput(output))
		return
	}

	hostMarker := verifyMarkerName()
	root, err := os.OpenRoot(current.Directory)
	if err != nil {
		recorder.skip("project mount",
			"%s is writable, but cannot open %s: %v",
			session.WorkspaceDir, current.Directory, err)
		return
	}
	defer root.Close()
	file, err := root.OpenFile(
		hostMarker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		recorder.skip("project mount",
			"%s is writable, but cannot write to %s: %v",
			session.WorkspaceDir, current.Directory, err)
		return
	}
	_ = file.Close()
	defer root.Remove(hostMarker)

	hostGuestFile := session.WorkspaceDir + "/" + hostMarker
	status, _, err = runInBoxShell(ctx, current,
		"test -e "+quoteForBoxShell(hostGuestFile))
	if err != nil || status != 0 {
		recorder.fail("project mount",
			"%s is not %s",
			session.WorkspaceDir, current.Directory)
		return
	}
	recorder.pass("project mount", "%s is writable and is %s",
		session.WorkspaceDir, current.Directory)
}

func checkWorkspaceIsIsolatedDisk(
	ctx context.Context, current *session.Session, recorder *resultRecorder,
) {
	guestFile := session.WorkspaceDir + "/" + verifyMarkerName()
	status, output, err := runInBoxShell(ctx, current,
		"touch "+quoteForBoxShell(guestFile)+" && rm -f "+
			quoteForBoxShell(guestFile))
	if err != nil || status != 0 {
		recorder.fail("workspace disk",
			"%s is not writable: %s",
			session.WorkspaceDir, firstLineOfOutput(output))
		return
	}
	status, mountsOutput, err := current.RunQuiet(ctx, "cat", "/proc/mounts")
	if err != nil || status != 0 {
		recorder.fail("workspace disk",
			"cannot read /proc/mounts: %s", firstLineOfOutput(mountsOutput))
		return
	}
	fsType, options, found := ParseProcMount(mountsOutput, session.WorkspaceDir)
	if !found {
		recorder.fail("workspace disk",
			"%s is not mounted", session.WorkspaceDir)
		return
	}
	if fsType != "ext4" {
		recorder.fail("workspace disk",
			"%s uses %s filesystem. It must use ext4",
			session.WorkspaceDir, fsType)
		return
	}
	if !slices.Contains(options, "nosuid") ||
		!slices.Contains(options, "nodev") {
		recorder.fail("workspace disk",
			"%s is missing nosuid or nodev (%s)",
			session.WorkspaceDir, strings.Join(options, ","))
		return
	}
	recorder.pass("workspace disk",
		"%s is writable ext4 (nosuid, nodev)", session.WorkspaceDir)
}

func ParseProcMount(content, target string) (string, []string, bool) {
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

func checkGitHooksAreReadOnly(
	ctx context.Context, current *session.Session, recorder *resultRecorder,
) {
	if current.IsHostlessMode() {
		recorder.skip("git hooks", "workspace is an isolated box disk")
		return
	}
	if !directoryIsPresent(filepath.Join(current.Directory, ".git", "hooks")) {
		recorder.skip("git hooks", "this project has no git hooks")
		return
	}
	guestFile := session.WorkspaceDir + "/.git/hooks/" + verifyMarkerName()
	quoted := quoteForBoxShell(guestFile)
	status, _, err := runInBoxShell(ctx, current, "touch "+quoted)
	if err != nil {
		recorder.fail("git hooks",
			"cannot run the test in the box: %v", err)
		return
	}
	if status == 0 {
		_, _, _ = runInBoxShell(ctx, current, "rm -f "+quoted)
		recorder.fail("git hooks", "writable from the box")
		return
	}
	if !sudoIsGrantedInBox(current) {
		recorder.pass("git hooks", "read-only from the box")
		return
	}
	status, _, err = runInBoxShell(ctx, current, "sudo -n touch "+quoted)
	if err != nil {
		recorder.fail("git hooks",
			"cannot run the test in the box: %v", err)
		return
	}
	if status == 0 {
		_, _, _ = runInBoxShell(ctx, current, "sudo -n rm -f "+quoted)
		recorder.fail("git hooks", "writable by root in the box")
		return
	}
	recorder.pass("git hooks", "read-only from the box, also for root")
}

func checkGitConfigIsReadOnly(
	ctx context.Context, current *session.Session, recorder *resultRecorder,
) {
	if current.IsHostlessMode() {
		recorder.skip("git config", "workspace is an isolated box disk")
		return
	}
	if !directoryIsPresent(filepath.Join(current.Directory, ".git")) {
		recorder.skip("git config", "this project has no git directory")
		return
	}
	command := ": >> " + quoteForBoxShell(session.WorkspaceDir+"/.git/config")
	status, _, err := runInBoxShell(ctx, current, command)
	if err != nil {
		recorder.fail("git config",
			"cannot run the test in the box: %v", err)
		return
	}
	if status == 0 {
		recorder.fail("git config", "writable from the box")
		return
	}
	if !sudoIsGrantedInBox(current) {
		recorder.pass("git config", "read-only from the box")
		return
	}
	status, _, err = runInBoxShell(ctx, current,
		"sudo -n sh -c "+quoteForBoxShell(command))
	if err != nil {
		recorder.fail("git config",
			"cannot run the test in the box: %v", err)
		return
	}
	if status == 0 {
		recorder.fail("git config", "writable by root in the box")
		return
	}
	recorder.pass("git config", "read-only from the box, also for root")
}

func checkHostFilesystemIsNotVisible(
	ctx context.Context, current *session.Session, recorder *resultRecorder,
) {
	if current.HomeDir == "" {
		recorder.skip("host filesystem",
			"this host has no home directory")
		return
	}
	status, _, err := runInBoxShell(ctx, current,
		"test -e "+quoteForBoxShell(current.HomeDir))
	if err != nil {
		recorder.fail("host filesystem",
			"cannot run the test in the box: %v", err)
		return
	}
	if status == 0 {
		recorder.fail("host filesystem", "%s exists inside the box",
			current.HomeDir)
		return
	}
	recorder.pass("host filesystem", "%s is not in the box", current.HomeDir)
}

func checkDirectEgressIsRefused(
	ctx context.Context, current *session.Session, recorder *resultRecorder,
) {
	status, output, err := runInBoxShell(ctx, current,
		"command -v curl >/dev/null || exit 99; "+
			"curl --max-time 3 --noproxy '*' https://1.1.1.1")
	if err != nil {
		recorder.fail("direct egress",
			"cannot run the test in the box: %v", err)
		return
	}
	switch status {
	case 99:
		recorder.skip("direct egress", "`curl` is not in the box")
	case 0:
		recorder.fail("direct egress",
			"the box reached 1.1.1.1 without the broker: %s",
			firstLineOfOutput(output))
	default:
		recorder.pass("direct egress", "refused")
	}
}

func checkBrokerIsReachable(
	ctx context.Context, current *session.Session, recorder *resultRecorder,
) {
	status, output, err := current.RunQuiet(ctx, session.GuestBinary, "ready")
	if err != nil {
		recorder.fail("broker",
			"cannot run the test in the box: %v", err)
		return
	}
	if status != 0 {
		recorder.fail("broker",
			"the guest cannot reach the broker: %s",
			firstLineOfOutput(output))
		return
	}
	recorder.pass("broker", "the guest can reach it")
}

func checkHostFirewallIsInstalled(
	ctx context.Context, current *session.Session, recorder *resultRecorder,
) {
	network, err := current.Isolator.Network(ctx, current.Overrides.Network)
	if err != nil {
		recorder.fail("host firewall",
			"cannot read the box network: %v", err)
		return
	}
	if network.Exists && !network.RequiresHostFirewall {
		recorder.pass("host firewall",
			"no host network interface (virtio-vsock)")
		return
	}
	spec := current.HostFirewallSpec(network)
	installed, err := hostfw.Status(ctx, spec, hostfw.SystemRunner)
	switch {
	case err != nil:
		recorder.fail("host firewall",
			"cannot read the firewall: %v", err)
	case installed == hostfw.StateInstalled:
		recorder.pass("host firewall",
			"a box can reach the host only on %s",
			hostfw.FormatPorts(hostfw.OpenPorts(spec)))
	case installed == hostfw.StateUnsupported:
		recorder.skip("host firewall",
			"this host does not support the firewall rules")
	default:
		recorder.fail("host firewall",
			"the rules are %s. Run `prison host firewall`", installed)
	}
}

func checkFirewallRulesAreOutOfReach(
	ctx context.Context, current *session.Session, recorder *resultRecorder,
) {
	status, _, err := runInBoxShell(ctx, current,
		"command -v iptables >/dev/null || exit 99; iptables -F")
	if err != nil {
		recorder.fail("in-box firewall",
			"cannot run the test in the box: %v", err)
		return
	}
	switch status {
	case 99:
		recorder.skip("in-box firewall", "`iptables` is not in the box")
	case 0:
		recorder.fail("in-box firewall",
			"the session user can flush the rules")
	default:
		recorder.pass("in-box firewall",
			"the session user cannot change it")
	}
}

// checkPublishedPortsAreLoopbackOnly binds each port on the other host
// addresses. A failed bind means that the port is exposed there.
func checkPublishedPortsAreLoopbackOnly(
	current *session.Session, recorder *resultRecorder,
) {
	ports := recordedHostPorts(current)
	if len(ports) == 0 {
		recorder.skip("published ports", "this box publishes no ports")
		return
	}
	addresses := hostAddressesBeyondLoopback()
	if len(addresses) == 0 {
		recorder.skip("published ports",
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
		recorder.fail("published ports",
			"exposed on %s", strings.Join(held, ", "))
		return
	}
	recorder.pass("published ports", "%d on the loopback address only",
		len(ports))
}

func checkShadowedDirectoriesAreIsolated(
	ctx context.Context, current *session.Session, recorder *resultRecorder,
) {
	paths := current.ShadowPaths()
	if len(paths) == 0 {
		recorder.skip("shadowed paths", "none")
		return
	}
	root, err := os.OpenRoot(current.Directory)
	if err != nil {
		recorder.fail("shadowed paths",
			"cannot open %s: %v", current.Directory, err)
		return
	}
	defer root.Close()
	checked := 0
	var leaked []string
	for _, path := range paths {
		marker := verifyMarkerName()
		guestFile := session.WorkspaceDir + "/" + path + "/" + marker
		quoted := quoteForBoxShell(guestFile)
		status, _, err := runInBoxShell(ctx, current, "touch "+quoted)
		if err != nil {
			recorder.fail("shadowed paths",
				"cannot run the test in the box: %v", err)
			return
		}
		if status != 0 {
			continue
		}
		checked++
		relFile := filepath.Join(filepath.FromSlash(path), marker)
		if _, err := root.Lstat(relFile); err == nil {
			leaked = append(leaked, path)
			_ = root.Remove(relFile)
		}
		_, _, _ = runInBoxShell(ctx, current, "rm -f "+quoted)
	}
	switch {
	case checked == 0:
		recorder.skip("shadowed paths", "cannot write to them in the box")
	case len(leaked) > 0:
		recorder.fail("shadowed paths",
			"the host can see box files in %s", strings.Join(leaked, ", "))
	default:
		recorder.pass("shadowed paths", "%d are isolated", checked)
	}
}

func runInBoxShell(
	ctx context.Context, current *session.Session, snippet string,
) (int, string, error) {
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
	return filterNonLoopbackAddresses(interfaceAddresses)
}

func filterNonLoopbackAddresses(interfaceAddresses []net.Addr) []string {
	var addresses []string
	for _, interfaceAddress := range interfaceAddresses {
		network, ok := interfaceAddress.(*net.IPNet)
		if !ok || network.IP == nil {
			continue
		}
		if !network.IP.IsGlobalUnicast() {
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
	var suffix [8]byte
	_, _ = rand.Read(suffix[:])
	return fmt.Sprintf(".prison-verify-%d-%s",
		os.Getpid(), hex.EncodeToString(suffix[:]))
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

func directoryIsPresent(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

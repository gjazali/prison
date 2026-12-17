package session

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"prison/internal/hostfw"
	"prison/internal/isolator"
)

func (s *Session) ensureHostFirewall(
	ctx context.Context, network isolator.NetworkInfo) error {
	if !s.hostFirewallIsMissing(network) {
		return nil
	}
	spec := s.HostFirewallSpec(network)
	console := s.Console()
	errOut := console.Err
	if errOut == nil {
		errOut = os.Stderr
	}
	console.Progress(
		"installing the host packet filter rules")
	printHostSetupBlock(errOut, hostfw.Describe())
	printHostSetupBlock(errOut, strings.Split(
		strings.TrimSuffix(hostfw.Rules(spec), "\n"), "\n"))
	err := hostfw.Install(
		ctx, spec, s.Root.Path, hostfw.SystemRunner, errOut)
	if err != nil {
		return fmt.Errorf("cannot install the host packet filter rules: %w. "+
			"Run `prison host firewall`", err)
	}
	return nil
}

func printHostSetupBlock(w io.Writer, lines []string) {
	for _, line := range lines {
		fmt.Fprintf(w, "    %s\n", line)
	}
}

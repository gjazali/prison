package session

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"prison"
	"prison/internal/broker/control"
	"prison/internal/config"
	"prison/internal/hostfw"
	"prison/internal/image"
	"prison/internal/isolator"
	"prison/internal/plugin"
	"prison/internal/state"
)

const (
	listenerReadyTimeout  = 10 * time.Second
	listenerReadyInterval = 500 * time.Millisecond
)

type UpOptions struct {
	Recreate       bool
	Ports          []int
	AllowGlobalMCP bool
	WorkspaceMode  string
	Disk           string
	Source         *SourceSpec
}

type UpResult struct {
	Client   *control.Client
	Image    string
	Ports    []isolator.PortMapping
	Network  isolator.NetworkInfo
	Created  bool
	Shadow   []string
	Probe    ProbeResult
	Gateway  string
	Unlocked bool
	Ingest   *IngestResult
}

func (s *Session) Up(ctx context.Context, options UpOptions) (*UpResult, error) {
	if err := s.Isolator.Require(ctx); err != nil {
		return nil, err
	}
	if options.AllowGlobalMCP {
		s.AllowGlobalMCP = true
	}
	if options.WorkspaceMode != "" {
		if options.WorkspaceMode != state.WorkspaceModeMount &&
			options.WorkspaceMode != state.WorkspaceModeHostless {
			return nil, fmt.Errorf(
				`workspace mode %q must be "mount" or "hostless"`,
				options.WorkspaceMode)
		}
		s.ExplicitWorkspace = options.WorkspaceMode
	}
	if options.Disk != "" {
		if err := config.ValidateDiskSize("--disk", options.Disk); err != nil {
			return nil, err
		}
		s.ExplicitDisk = options.Disk
	}
	if len(options.Ports) > 0 {
		ports, err := normalizeExplicitPorts(options.Ports)
		if err != nil {
			return nil, err
		}
		s.ExplicitPorts = &ports
	}
	if options.Disk != "" && !s.IsHostlessMode() {
		return nil, fmt.Errorf(
			"`--disk` requires hostless mode (pass `--clone`, `--empty`, or a source)")
	}
	s.WarnAboutUntrustedConfiguration()

	record, err := s.ensureRecord()
	if err != nil {
		return nil, err
	}
	pendingSource := s.pendingIngestSource(record, options.Source)
	result := &UpResult{}

	client, err := s.ensureBroker(ctx)
	if err != nil {
		return nil, err
	}
	result.Client = client

	result.Unlocked, err = s.unlockVaultIfNeeded(ctx, client)
	if err != nil {
		return nil, err
	}

	network, err := s.ensureNetwork(ctx)
	if err != nil {
		return nil, err
	}
	result.Network = network
	result.Gateway = network.Gateway

	sudo := config.ResolveSudo(s.Overrides, s.Config)
	if err := s.ensureHostFirewall(ctx, network); err != nil {
		return nil, err
	}
	if sudo {
		s.Console().Warn("this box has sudo")
	}
	s.warnAboutInBoxLogin()

	ports, err := s.resolveAndRecordPorts(record)
	if err != nil {
		return nil, err
	}
	result.Ports = ports

	shadowPaths := s.ShadowPaths()
	result.Shadow = shadowPaths
	if err := s.prepareDirectories(shadowPaths); err != nil {
		return nil, err
	}

	imageTag, builderStarted, err := s.ensureImageKeepingBuilder(ctx, nil)
	if err != nil {
		return nil, err
	}
	releaseBuilderOnce := func() {
		if !builderStarted {
			return
		}
		builderStarted = false
		if relErr := s.Isolator.ReleaseBuilder(context.WithoutCancel(ctx)); relErr != nil {
			s.Console().Warn("cannot stop the image builder: %v", relErr)
		}
	}
	defer releaseBuilderOnce()
	result.Image = imageTag

	// The token must exist before the profile push. Otherwise the broker
	// does not accept the box until its next poll.
	if _, err := s.Project.Token(); err != nil {
		return nil, err
	}
	if err := s.pushProfile(ctx, client); err != nil {
		return nil, err
	}
	revokeGitEgress := func() {}
	if pendingSource != nil && pendingSource.Kind == SourceKindGit &&
		s.IsHostlessMode() && len(pendingSource.GitEgressPatterns) > 0 {
		revoke, err := s.grantTempEgress(ctx, client,
			pendingSource.GitEgressPatterns)
		if err != nil {
			return nil, err
		}
		revokeGitEgress = revoke
		defer func() { revokeGitEgress() }()
	}
	s.reportMissingInmateCredentials(ctx, client)
	s.reportRequiredSecrets()

	created, err := s.createOrStartBox(ctx, record, boxSpec{
		ImageTag:    imageTag,
		Ports:       ports,
		ShadowPaths: shadowPaths,
		Sudo:        sudo,
		Recreate:    options.Recreate,
	})
	releaseBuilderOnce()
	if err != nil {
		return nil, err
	}
	result.Created = created

	if err := s.ensureBrokerListener(ctx, client, network.Gateway); err != nil {
		return nil, err
	}

	if err := s.WaitUntilReady(ctx); err != nil {
		return nil, err
	}
	s.publishPorts(ctx, client, ports)

	if pendingSource != nil && !record.Seeded &&
		record.Box != nil &&
		record.Box.Workspace == state.WorkspaceModeHostless {
		ingestResult, err := s.ingestWorkspace(ctx, pendingSource)
		revokeGitEgress()
		if err != nil {
			return nil, err
		}
		result.Ingest = ingestResult
		record.Seeded = true
		if err := s.Project.SaveRecord(record); err != nil {
			return nil, err
		}
	} else {
		revokeGitEgress()
	}

	s.runHostOperations(ctx, client)
	s.reconcileInmateJSONPlugins(s.Inmates)
	s.reconcileMCP(s.Inmates)
	s.runBoxCommands(ctx)

	if err := s.runSetup(ctx, false); err != nil {
		return nil, err
	}
	if err := s.runInmatePlugins(ctx, false); err != nil {
		return nil, err
	}

	probe, err := s.probeInmateCommands(ctx)
	if err != nil {
		return nil, err
	}
	result.Probe = probe
	return result, nil
}

func (s *Session) resolveAndRecordPorts(record *state.ProjectRecord) ([]isolator.PortMapping, error) {
	ports, err := s.ResolvePorts()
	if err != nil {
		return nil, err
	}
	_, portsAreExplicit := s.resolveConfiguredPorts()
	if ports == nil && !portsAreExplicit && !s.IsHostlessMode() {
		s.Console().Warn("%s", PortsExhaustedMessage(
			s.Overrides.PortBase, s.Overrides.PortLimit))
	}
	// The record saves the block now so that another project cannot take it.
	if len(ports) > 0 && !portsAreExplicit && !s.IsHostlessMode() &&
		record.PortBlock != ports[0].Host {
		record.PortBlock = ports[0].Host
		if err := s.Project.SaveRecord(record); err != nil {
			return nil, err
		}
	}
	return ports, nil
}

func (s *Session) ensureRecord() (*state.ProjectRecord, error) {
	record := s.Record
	if record == nil {
		record = &state.ProjectRecord{
			Path:    s.Directory,
			Created: time.Now(),
		}
	}
	if s.Directory != "" {
		record.Path = s.Directory
	}
	if record.WorkspaceMode == "" && record.Box == nil {
		record.WorkspaceMode = s.WorkspaceMode()
	}
	if s.AllowGlobalMCP {
		record.AllowGlobalMCP = true
	}
	if err := s.Project.SaveRecord(record); err != nil {
		return nil, err
	}
	s.Record = record
	return record, nil
}

func normalizeExplicitPorts(raw []int) ([]int, error) {
	seen := make(map[int]bool, len(raw))
	ports := make([]int, 0, len(raw))
	for _, port := range raw {
		if err := config.ValidatePort("--port", port); err != nil {
			return nil, err
		}
		if seen[port] {
			continue
		}
		seen[port] = true
		ports = append(ports, port)
	}
	return ports, nil
}

func (s *Session) ensureNetwork(
	ctx context.Context) (isolator.NetworkInfo, error) {
	if err := s.Isolator.EnsureNetwork(ctx, s.Overrides.Network); err != nil {
		return isolator.NetworkInfo{}, err
	}
	network, err := s.Isolator.Network(ctx, s.Overrides.Network)
	if err != nil {
		return isolator.NetworkInfo{}, err
	}
	if !network.HostOnly {
		return network, fmt.Errorf(
			"the %s network is not host-only. Delete it and run `prison up`",
			s.Overrides.Network)
	}
	return network, nil
}

func (s *Session) hostFirewallIsMissing(network isolator.NetworkInfo) bool {
	if network.SubnetV4 == "" {
		return false
	}
	fwState, err := hostfw.Status(context.Background(),
		s.HostFirewallSpec(network), s.Root.Path, hostfw.SystemRunner)
	if err != nil {
		return true
	}
	return fwState != hostfw.StateInstalled && fwState != hostfw.StateUnsupported
}

func (environment *Environment) HostFirewallSpec(
	network isolator.NetworkInfo) hostfw.Spec {
	return hostfw.Spec{
		SubnetV4:   network.SubnetV4,
		SubnetV6:   network.SubnetV6,
		BrokerPort: environment.Overrides.BrokerPort,
	}
}

func (s *Session) prepareDirectories(shadowPaths []string) error {
	if s.IsHostlessMode() {
		diskBytes, err := config.ParseSizeBytes(s.WorkspaceDiskSize())
		if err != nil {
			return fmt.Errorf("invalid workspace disk size: %w", err)
		}
		if _, err := s.Project.EnsureWorkspaceDisk(diskBytes); err != nil {
			return err
		}
	} else {
		for _, relative := range shadowPaths {
			if err := os.MkdirAll(s.Project.ShadowDir(relative), 0o755); err != nil {
				return err
			}
		}
		// Mode 0555 makes the `.git/hooks` overlay read-only.
		if err := os.MkdirAll(s.Project.EmptyDir(), 0o555); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(s.Project.MiseDir(), 0o700); err != nil {
		return err
	}
	for _, inmate := range s.Inmates {
		for _, guestPath := range inmate.Persist.Paths {
			host := s.hostPathForGuestPath(inmate, guestPath)
			if err := os.MkdirAll(host, 0o700); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Session) ImagePlan(revisions map[string]int) (*image.Plan, error) {
	foundation, err := image.ResolveFoundation(s.Inmates, s.Overrides.Foundation)
	if err != nil {
		return nil, err
	}
	return image.NewPlan(s.Assets, prison.BaseImageDir, s.Inmates,
		foundation, s.HostUID, revisions)
}

func (s *Session) ensureImageKeepingBuilder(
	ctx context.Context, revisions map[string]int,
) (string, bool, error) {
	if s.Overrides.Image != "" {
		return s.Overrides.Image, false, nil
	}
	if revisions == nil {
		var err error
		revisions, err = s.Root.InmateRevisions()
		if err != nil {
			return "", false, err
		}
	}
	plan, err := s.ImagePlan(revisions)
	if err != nil {
		return "", false, err
	}
	started, err := image.EnsureKeepingBuilder(ctx, s.Isolator, plan, os.Stderr)
	if err != nil {
		if started {
			_ = s.Isolator.ReleaseBuilder(context.WithoutCancel(ctx))
		}
		return "", false, err
	}
	return plan.Final, started, nil
}

func (s *Session) ensureImage(
	ctx context.Context, revisions map[string]int,
) (string, error) {
	if s.Overrides.Image != "" {
		return s.Overrides.Image, nil
	}
	if revisions == nil {
		var err error
		revisions, err = s.Root.InmateRevisions()
		if err != nil {
			return "", err
		}
	}
	plan, err := s.ImagePlan(revisions)
	if err != nil {
		return "", err
	}
	if err := image.Ensure(ctx, s.Isolator, plan, os.Stderr); err != nil {
		return "", err
	}
	return plan.Final, nil
}

func (s *Session) BuildImage(ctx context.Context) (string, error) {
	return s.ensureImage(ctx, nil)
}

func (s *Session) BuildImageWithRevisions(
	ctx context.Context, revisions map[string]int,
) (string, error) {
	return s.ensureImage(ctx, revisions)
}

func (s *Session) probeInmateCommands(
	ctx context.Context,
) (ProbeResult, error) {
	var commands []string
	for _, inmate := range s.Inmates {
		if name := FirstWord(inmate.Command.Run); name != "" {
			commands = append(commands, name)
		}
	}
	if len(commands) == 0 {
		return ProbeResult{Commands: map[string]bool{}}, nil
	}
	return s.Probe(ctx, commands, "")
}

func FirstWord(line string) string {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func (s *Session) WarnAboutUntrustedConfiguration() {
	if !s.ConfigPresent || s.ConfigTrusted {
		return
	}
	if s.wasTrustedBefore() {
		s.Console().Warn("prison.toml changed after approval. Run `prison trust`")
		return
	}
	s.Console().Warn("prison.toml is not trusted. Run `prison trust`")
}

func (s *Session) wasTrustedBefore() bool {
	if s.Record != nil && s.Record.TrustedConfigSHA256 != "" {
		return true
	}
	_, err := os.Stat(s.Project.TrustedConfigCopy())
	return err == nil
}

func (s *Session) InmateByName(name string) (*plugin.Inmate, bool) {
	for _, inmate := range s.Inmates {
		if inmate.Name == name {
			return inmate, true
		}
	}
	for _, inmate := range s.Inmates {
		if inmate.HasAlias(name) {
			return inmate, true
		}
	}
	return nil, false
}

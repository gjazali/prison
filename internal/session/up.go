package session

import (
	"context"
	"fmt"
	"sync"
	"time"

	"prison/internal/broker/control"
	"prison/internal/config"
	"prison/internal/isolator"
	"prison/internal/state"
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
	Client   control.BrokerControl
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

func (s *Session) Up(
	ctx context.Context, options UpOptions,
) (*UpResult, error) {
	if err := s.Isolator.Require(ctx); err != nil {
		return nil, err
	}
	if err := s.applyUpOptions(options); err != nil {
		return nil, err
	}
	s.WarnAboutUntrustedConfiguration()

	record, err := s.ensureRecord()
	if err != nil {
		return nil, err
	}
	pendingSource := s.pendingIngestSource(record, options.Source)
	result := &UpResult{}

	client, unlocked, err := s.prepareBrokerForUp(ctx)
	if err != nil {
		return nil, err
	}
	result.Client = client
	result.Unlocked = unlocked

	network, sudo, err := s.prepareNetworkAndFirewall(ctx)
	if err != nil {
		return nil, err
	}
	result.Network = network
	result.Gateway = network.Gateway

	ports, shadowPaths, err := s.prepareStorageAndPorts(record)
	if err != nil {
		return nil, err
	}
	result.Ports = ports
	result.Shadow = shadowPaths

	imageTag, releaseBuilder, err := s.prepareBoxImage(ctx)
	if err != nil {
		return nil, err
	}
	defer releaseBuilder()
	result.Image = imageTag

	revokeGitEgress, err := s.syncBrokerForUp(ctx, client, pendingSource)
	if err != nil {
		return nil, err
	}
	defer revokeGitEgress()

	created, err := s.createOrStartBox(ctx, record, boxSpec{
		ImageTag:    imageTag,
		Ports:       ports,
		ShadowPaths: shadowPaths,
		Sudo:        sudo,
		Recreate:    options.Recreate,
	})
	releaseBuilder()
	if err != nil {
		return nil, err
	}
	result.Created = created

	if err := s.waitForBoxReady(ctx, client, network.Gateway, ports); err != nil {
		return nil, err
	}

	ingestResult, err := s.seedHostlessWorkspace(ctx, record, pendingSource)
	revokeGitEgress()
	if err != nil {
		return nil, err
	}
	result.Ingest = ingestResult

	if err := s.reconcileBoxState(ctx, client); err != nil {
		return nil, err
	}

	probe, err := s.probeInmateCommands(ctx)
	if err != nil {
		return nil, err
	}
	result.Probe = probe
	return result, nil
}

func (s *Session) applyUpOptions(options UpOptions) error {
	if options.WorkspaceMode != "" &&
		options.WorkspaceMode != state.WorkspaceModeMount &&
		options.WorkspaceMode != state.WorkspaceModeHostless {
		return fmt.Errorf(
			`workspace mode %q must be "mount" or "hostless"`,
			options.WorkspaceMode)
	}
	if options.Disk != "" {
		if err := config.ValidateDiskSize("--disk", options.Disk); err != nil {
			return err
		}
		effectiveMode := s.WorkspaceMode()
		if !s.IsHostlessProject() && options.WorkspaceMode != "" {
			effectiveMode = options.WorkspaceMode
		}
		if effectiveMode != state.WorkspaceModeHostless {
			return fmt.Errorf(
				"`--disk` requires hostless mode " +
					"(pass `--clone`, `--empty`, or a source)")
		}
	}
	var explicitPorts *[]int
	if len(options.Ports) > 0 {
		ports, err := normalizeExplicitPorts(options.Ports)
		if err != nil {
			return err
		}
		explicitPorts = &ports
	}
	if options.AllowGlobalMCP {
		s.AllowGlobalMCP = true
	}
	if options.WorkspaceMode != "" {
		s.ExplicitWorkspace = options.WorkspaceMode
	}
	if options.Disk != "" {
		s.ExplicitDisk = options.Disk
	}
	if explicitPorts != nil {
		s.ExplicitPorts = explicitPorts
	}
	return nil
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

func (s *Session) prepareBrokerForUp(
	ctx context.Context,
) (control.BrokerControl, bool, error) {
	client, err := s.ensureBroker(ctx)
	if err != nil {
		return nil, false, err
	}
	unlocked, err := s.unlockVaultIfNeeded(ctx, client)
	if err != nil {
		return nil, false, err
	}
	return client, unlocked, nil
}

func (s *Session) prepareNetworkAndFirewall(
	ctx context.Context,
) (isolator.NetworkInfo, bool, error) {
	network, err := s.ensureNetwork(ctx)
	if err != nil {
		return isolator.NetworkInfo{}, false, err
	}
	sudo := config.ResolveSudo(s.Overrides, s.Config)
	if err := s.ensureHostFirewall(ctx, network); err != nil {
		return isolator.NetworkInfo{}, false, err
	}
	if sudo {
		s.Console().Warn("this box has sudo")
	}
	s.warnAboutInBoxLogin()
	return network, sudo, nil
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

func (s *Session) prepareStorageAndPorts(
	record *state.ProjectRecord,
) ([]isolator.PortMapping, []string, error) {
	ports, err := s.resolveAndRecordPorts(record)
	if err != nil {
		return nil, nil, err
	}
	shadowPaths := s.ShadowPaths()
	if err := s.prepareDirectories(shadowPaths); err != nil {
		return nil, nil, err
	}
	return ports, shadowPaths, nil
}

func (s *Session) prepareBoxImage(
	ctx context.Context,
) (string, func(), error) {
	imageTag, builderStarted, err := s.ensureImageKeepingBuilder(ctx, nil)
	if err != nil {
		return "", nil, err
	}
	if !builderStarted {
		return imageTag, func() {}, nil
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			releaseErr := isolator.ReleaseBuilder(
				context.WithoutCancel(ctx), s.Isolator)
			if releaseErr != nil {
				s.Console().Warn("cannot stop the image builder: %v", releaseErr)
			}
		})
	}
	return imageTag, release, nil
}

func (s *Session) syncBrokerForUp(
	ctx context.Context, client control.BrokerControl, pendingSource *SourceSpec,
) (func(), error) {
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
	}
	s.reportMissingInmateCredentials(ctx, client)
	s.reportRequiredSecrets()
	return revokeGitEgress, nil
}

func (s *Session) waitForBoxReady(
	ctx context.Context, client control.BrokerControl,
	gateway string, ports []isolator.PortMapping,
) error {
	if err := s.ensureBrokerListener(ctx, client, gateway); err != nil {
		return err
	}
	if err := s.WaitUntilReady(ctx); err != nil {
		return err
	}
	s.publishPorts(ctx, client, ports)
	return nil
}

func (s *Session) seedHostlessWorkspace(
	ctx context.Context, record *state.ProjectRecord, pendingSource *SourceSpec,
) (*IngestResult, error) {
	if pendingSource == nil || record.Seeded ||
		record.Box == nil ||
		record.Box.Workspace != state.WorkspaceModeHostless {
		return nil, nil
	}
	ingestResult, err := s.ingestWorkspace(ctx, pendingSource)
	if err != nil {
		return nil, err
	}
	record.Seeded = true
	if err := s.Project.SaveRecord(record); err != nil {
		return nil, err
	}
	return ingestResult, nil
}

func (s *Session) reconcileBoxState(
	ctx context.Context, client control.BrokerControl,
) error {
	s.runHostOperations(ctx, client)
	s.reconcileInmateJSONPlugins(s.Inmates)
	s.reconcileMCP(s.Inmates)
	s.runBoxCommands(ctx)

	if err := s.runSetup(ctx, false); err != nil {
		return err
	}
	return s.runInmatePlugins(ctx, false)
}

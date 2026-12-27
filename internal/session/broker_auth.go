package session

import (
	"context"
	"fmt"
	"strings"
	"time"

	"prison/internal/broker/brokerlog"
	"prison/internal/broker/control"
	"prison/internal/plugin"
	"prison/internal/vault"
)

const (
	listenerReadyTimeout  = 10 * time.Second
	listenerReadyInterval = 500 * time.Millisecond
	brokerReloadTimeout   = 5 * time.Second
	brokerStopTimeout     = 5 * time.Second
	brokerStopPoll        = 100 * time.Millisecond
)

func (e *Environment) ensureBrokerClient(
	ctx context.Context,
) (control.BrokerControl, error) {
	if e != nil && e.BrokerClient != nil {
		return e.BrokerClient, nil
	}
	spawn := func() error {
		return control.SpawnDetached(e.Executable,
			[]string{"broker", "serve"}, e.Root.BrokerLog()+".err")
	}
	client, err := control.EnsureRunning(ctx, control.EnsureOptions{
		SocketPath:   e.Root.BrokerSocket(),
		LogDirectory: e.Root.Path,
		Version:      e.Version,
		Spawn:        spawn,
	})
	if err != nil {
		return nil, fmt.Errorf("cannot start the broker: %w", err)
	}
	return client, nil
}

func (e *Environment) ReloadRunningBroker(ctx context.Context) {
	client := e.BrokerControl()
	if client == nil {
		return
	}
	rpcCtx, cancel := context.WithTimeout(ctx, brokerReloadTimeout)
	defer cancel()
	if client.Alive(rpcCtx) {
		if err := client.Reload(rpcCtx); err != nil {
			e.Console().Warn("cannot reload the running broker: %v", err)
		}
	}
}

// SyncBrokerVault unlocks a running broker with `passphrase`, or reloads an
// unlocked broker so that changes apply immediately.
func (e *Environment) SyncBrokerVault(ctx context.Context, passphrase string) {
	client := e.BrokerControl()
	if client == nil {
		return
	}
	rpcCtx, cancel := context.WithTimeout(ctx, brokerReloadTimeout)
	defer cancel()
	status, err := client.Status(rpcCtx)
	if err != nil {
		return
	}
	if status.Vault != control.VaultUnlocked && passphrase != "" {
		if err := client.Unlock(rpcCtx, passphrase); err != nil {
			e.Console().Warn("cannot unlock the running broker: %v", err)
			return
		}
	}
	if err := client.Reload(rpcCtx); err != nil {
		e.Console().Warn("cannot reload the running broker: %v", err)
	}
}

func (e *Environment) RestartBroker(
	ctx context.Context,
) (*control.Status, error) {
	client := e.BrokerControl()
	if client != nil && client.Alive(ctx) {
		if err := client.Shutdown(ctx); err != nil {
			return nil, fmt.Errorf("cannot stop the broker: %w", err)
		}
		deadline := time.Now().Add(brokerStopTimeout)
		for client.Alive(ctx) {
			if !time.Now().Before(deadline) {
				return nil, fmt.Errorf(
					"the broker on %s did not stop in time",
					client.SocketPath())
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(brokerStopPoll):
			}
		}
	}
	client, err := e.ensureBrokerClient(ctx)
	if err != nil {
		return nil, err
	}
	status, err := client.Status(ctx)
	if err != nil {
		return nil, fmt.Errorf(
			"cannot read the restarted broker status: %w", err)
	}
	return status, nil
}

func (e *Environment) ReadBrokerLog(
	ctx context.Context, query control.LogQuery,
) ([]brokerlog.Entry, error) {
	client := e.BrokerControl()
	if client != nil && client.Alive(ctx) {
		entries, err := client.Log(ctx, query)
		// The broker can stop after `Alive`, so this falls back to the log
		// file.
		if err == nil {
			return entries, nil
		}
	}
	return brokerlog.Read(e.Root.BrokerLog(), brokerlog.Filter{
		Kind:    query.Kind,
		Project: query.Project,
		Secret:  query.Secret,
		Limit:   query.Limit,
	})
}

func (s *Session) ensureBroker(
	ctx context.Context,
) (control.BrokerControl, error) {
	return s.ensureBrokerClient(ctx)
}

// EnsureBrokerReady makes sure that the broker is alive, matches this CLI
// version, listens on the box network gateway, and has this project's profile.
func (s *Session) EnsureBrokerReady(
	ctx context.Context,
) (control.BrokerControl, error) {
	client, err := s.ensureBroker(ctx)
	if err != nil {
		return nil, err
	}
	if network, err := s.Isolator.Network(ctx, s.Overrides.Network); err == nil &&
		network.Gateway != "" {
		if err := s.ensureBrokerListener(ctx, client, network.Gateway); err != nil {
			return nil, err
		}
	}
	if _, err := s.Project.Token(); err != nil {
		return nil, err
	}
	if err := s.pushProfile(ctx, client); err != nil {
		return nil, err
	}
	return client, nil
}

func (s *Session) ensureBrokerListener(
	ctx context.Context, client control.BrokerControl, gateway string,
) error {
	if gateway == "" {
		return nil
	}
	deadline := time.Now().Add(listenerReadyTimeout)
	var lastListener *control.Listener
	for {
		listener, err := client.Listen(ctx, gateway)
		if err != nil {
			return fmt.Errorf("cannot ask the broker to listen on %s: %w",
				gateway, err)
		}
		if listener != nil && listener.Bound {
			return nil
		}
		lastListener = listener
		if !time.Now().Before(deadline) {
			return fmt.Errorf("the broker is not listening on %s: %s",
				gateway, listenerFailureText(lastListener))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(listenerReadyInterval):
		}
	}
}

func (s *Session) unlockBrokerVault(
	ctx context.Context, client control.BrokerControl, strict bool,
) (bool, error) {
	if !s.Console().StdinIsTerminal() {
		if strict {
			return false, fmt.Errorf(
				"the vault is locked. Run `prison secret unlock`")
		}
		s.Console().Warn("the vault is locked. Run `prison secret unlock`")
		return false, nil
	}
	passphrase, err := s.Console().ReadSecret("vault passphrase: ")
	if err != nil {
		return false, err
	}
	if passphrase == "" {
		if strict {
			return false, fmt.Errorf(
				"the vault is locked. Run `prison secret unlock`")
		}
		s.Console().Warn("the vault stays locked")
		return false, nil
	}
	if err := client.Unlock(ctx, passphrase); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Session) unlockVaultIfNeeded(ctx context.Context,
	client control.BrokerControl) (bool, error) {
	if !vault.Exists(s.Root.VaultFile()) {
		return false, nil
	}
	grants, err := s.Project.Grants()
	if err != nil {
		return false, err
	}
	hasAuth, err := s.hasAuthInmates()
	if err != nil {
		return false, err
	}
	if len(grants) == 0 && !hasAuth {
		return false, nil
	}
	status, err := client.Status(ctx)
	if err != nil {
		return false, err
	}
	if status.Vault == control.VaultUnlocked {
		return true, nil
	}
	return s.unlockBrokerVault(ctx, client, false)
}

func (s *Session) hasAuthInmates() (bool, error) {
	profiles, err := s.inmateAuthProfiles()
	if err != nil {
		return false, err
	}
	return hasBrokerAuthInmates(s.Inmates, profiles), nil
}

func (s *Session) warnAboutInBoxLogin() {
	profiles, err := s.inmateAuthProfiles()
	if err != nil {
		s.Console().Warn("cannot read inmate auth profiles: %v", err)
		return
	}
	for _, inmate := range s.Inmates {
		if inmate != nil && inmate.Auth != nil &&
			profiles[inmate.Name] == vault.InBoxInmateProfile {
			s.Console().Warn(
				"the %s inmate uses in-box login; credentials stored "+
					"in this box can be read by code inside it",
				inmate.Name)
		}
	}
}

func (s *Session) pushProfile(
	ctx context.Context, client control.BrokerControl,
) error {
	profile, err := s.Profile()
	if err != nil {
		return err
	}
	return client.UpdateProject(ctx, s.Project.ID, control.ProjectUpdate{
		Profile: profile,
	})
}

func (s *Session) reportMissingInmateCredentials(
	ctx context.Context, client control.BrokerControl,
) {
	profiles, err := s.inmateAuthProfiles()
	if err != nil {
		s.Console().Warn("cannot read inmate auth profiles: %v", err)
		return
	}
	if !hasBrokerAuthInmates(s.Inmates, profiles) {
		return
	}
	if !vault.Exists(s.Root.VaultFile()) {
		for _, inmate := range s.Inmates {
			if !inmateUsesBrokerAuth(inmate, profiles) {
				continue
			}
			s.Console().Warn(
				"no credential for the %s inmate. Run `prison secret init`, "+
					"then `prison inmate auth set %s`",
				inmate.Name, inmate.Name)
		}
		return
	}
	if client == nil {
		return
	}
	status, err := client.Status(ctx)
	if err != nil {
		s.Console().Warn("cannot read the broker status: %v", err)
		return
	}
	if status.Vault != control.VaultUnlocked {
		return
	}
	active := s.matchActiveInmateCredentials(profiles, status)
	for _, inmate := range s.Inmates {
		if !inmateUsesBrokerAuth(inmate, profiles) {
			continue
		}
		if active[inmate.Name] != nil {
			continue
		}
		profile := selectedAuthProfile(profiles, inmate.Name)
		if profile != vault.DefaultInmateProfile {
			s.Console().Warn("no credential for the %s inmate in profile %q. "+
				"Run `prison inmate auth set %s --profile %s`",
				inmate.Name, profile, inmate.Name, profile)
			continue
		}
		s.Console().Warn("no credential for the %s inmate. "+
			"Run `prison inmate auth set %s`", inmate.Name, inmate.Name)
	}
}

func (s *Session) reportRequiredSecrets() {
	activeMCP := s.ActiveMCPServers()
	hasProjectRequired := s.Config != nil && len(s.Config.Secrets.Require) > 0
	if !hasProjectRequired && len(activeMCP) == 0 {
		return
	}
	granted, err := s.Project.Grants()
	if err != nil {
		return
	}
	held := map[string]bool{}
	for _, name := range granted {
		held[name] = true
	}
	warned := map[string]bool{}
	if hasProjectRequired {
		for _, name := range s.Config.Secrets.Require {
			if !held[name] && !warned[name] {
				warned[name] = true
				s.Console().Warn(
					"prison.toml requires %s but it is not granted. "+
						"Run `prison secret grant %s`", name, name)
			}
		}
	}
	for _, server := range activeMCP {
		for _, name := range server.RequiredSecrets() {
			if !held[name] && !warned[name] {
				warned[name] = true
				s.Console().Warn(
					"MCP server %q requires secret %s but it is not granted. "+
						"Run `prison secret grant %s`",
					server.Name, name, name)
			}
		}
	}
}

// EnsureInmateAuthReady makes sure that the vault is unlocked and has a
// credential for an inmate using broker-managed auth before a session starts.
func (s *Session) EnsureInmateAuthReady(ctx context.Context,
	client control.BrokerControl, inmate *plugin.Inmate) error {
	if inmate == nil || inmate.Auth == nil {
		return nil
	}
	profiles, err := s.inmateAuthProfiles()
	if err != nil {
		return err
	}
	if profiles[inmate.Name] == vault.InBoxInmateProfile {
		return nil
	}
	inBoxHint := ""
	if inmate.Auth.InBox != nil {
		inBoxHint = fmt.Sprintf(
			", or use `prison inmate auth in-box %s`", inmate.Name)
	}
	if !vault.Exists(s.Root.VaultFile()) {
		return fmt.Errorf(
			"no credential for the %s inmate. Run `prison secret init`, "+
				"then `prison inmate auth set %s`%s",
			inmate.Name, inmate.Name, inBoxHint)
	}
	if client == nil {
		client = s.BrokerControl()
	}
	if client == nil {
		return fmt.Errorf("cannot reach the broker")
	}
	status, err := client.Status(ctx)
	if err != nil {
		return err
	}
	if status.Vault != control.VaultUnlocked {
		if _, err := s.unlockBrokerVault(ctx, client, true); err != nil {
			return err
		}
		status, err = client.Status(ctx)
		if err != nil {
			return err
		}
	}
	profile := selectedAuthProfile(profiles, inmate.Name)
	held := heldInmateCredentials(status.InmateCredentials)
	if matchInmateCredential(inmate, profile, held) != nil {
		return nil
	}
	if profile != vault.DefaultInmateProfile {
		return fmt.Errorf(
			"no credential for the %s inmate in profile %q. "+
				"Run `prison inmate auth set %s --profile %s`",
			inmate.Name, profile, inmate.Name, profile)
	}
	return fmt.Errorf(
		"no credential for the %s inmate. Run `prison inmate auth set %s`%s",
		inmate.Name, inmate.Name, inBoxHint)
}

func listenerFailureText(listener *control.Listener) string {
	if listener == nil || listener.Error == "" {
		return "still trying"
	}
	if strings.Contains(listener.Error, "address already in use") {
		return listener.Error + ". Another prison state root uses " +
			"this port. Run `prison broker stop` in that root"
	}
	return listener.Error
}

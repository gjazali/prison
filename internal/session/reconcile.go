package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"prison/internal/config"
	"prison/internal/plugin"
)

func (s *Session) SetupCommands() []string {
	if s.Config == nil || len(s.Config.Setup.Commands) == 0 {
		return nil
	}
	return append([]string(nil), s.Config.Setup.Commands...)
}

func SetupSignature(commands []string) string {
	if len(commands) == 0 {
		return ""
	}
	digest := sha256.Sum256([]byte(strings.Join(commands, "\n")))
	return hex.EncodeToString(digest[:])[:16]
}

type signaturedCommand struct {
	progress     string
	command      string
	signatureKey string
}

// runSignaturedCommands runs each command in sequence and saves the signature
// only when every command succeeds, so a failed run repeats on the next
// `prison up`.
func (s *Session) runSignaturedCommands(
	ctx context.Context,
	steps []signaturedCommand,
	targetSignature *string,
	force bool,
) error {
	if len(steps) == 0 {
		return nil
	}
	keys := make([]string, len(steps))
	for index, step := range steps {
		keys[index] = step.signatureKey
	}
	signature := SetupSignature(keys)
	if !force && targetSignature != nil && *targetSignature == signature {
		return nil
	}
	tty := s.Console().StdoutIsTerminal()
	term := ""
	if tty {
		term = s.ResolveTerm(ctx)
	}
	// The nil client leaves granted secrets out of setup commands. Secrets are
	// for interactive sessions.
	environment, err := s.ExecEnvironment(ctx, nil, term)
	if err != nil {
		return err
	}
	for _, step := range steps {
		s.Console().Progress("%s", step.progress)
		status, err := s.runShell(ctx, step.command, environment, tty)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.Console().Warn("cannot run `%s`: %v", step.command, err)
			return nil
		}
		if status != 0 {
			s.Console().Warn(
				"`%s` exited %d. The next `prison up` will run it again",
				step.command, status)
			return nil
		}
	}
	if targetSignature != nil {
		*targetSignature = signature
		if s.Record != nil && s.Project != nil {
			if err := s.Project.SaveRecord(s.Record); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Session) runSetup(ctx context.Context, force bool) error {
	commands := s.SetupCommands()
	if len(commands) == 0 {
		return nil
	}
	steps := make([]signaturedCommand, len(commands))
	for index, line := range commands {
		steps[index] = signaturedCommand{
			progress:     "setup  " + line,
			command:      line,
			signatureKey: line,
		}
	}
	var target *string
	if s.Record != nil {
		target = &s.Record.SetupSignature
	}
	return s.runSignaturedCommands(ctx, steps, target, force)
}

func (s *Session) RunSetup(ctx context.Context, force bool) error {
	if err := s.runSetup(ctx, force); err != nil {
		return err
	}
	s.reconcileInmateJSONPlugins(s.Inmates)
	s.reconcileMCP(s.Inmates)
	return s.runInmatePlugins(ctx, force)
}

func updateManagedRecordMap(
	target *map[string][]string, name string, managed []string,
) {
	if len(managed) == 0 {
		delete(*target, name)
		if len(*target) == 0 {
			*target = nil
		}
		return
	}
	if *target == nil {
		*target = map[string][]string{}
	}
	(*target)[name] = managed
}

func (s *Session) reconcileManagedMap(
	inmates []*plugin.Inmate,
	target *map[string][]string,
	errorLabel string,
	reconcile func(
		inmate *plugin.Inmate, previous []string,
	) ([]string, bool, error),
) {
	changed := false
	for _, inmate := range inmates {
		if inmate == nil {
			continue
		}
		var previous []string
		if target != nil && *target != nil {
			previous = (*target)[inmate.Name]
		}
		managed, handled, err := reconcile(inmate, previous)
		if err != nil {
			s.Console().Warn("%s: cannot configure %s: %v",
				inmate.Name, errorLabel, err)
			continue
		}
		if !handled || target == nil || slices.Equal(previous, managed) {
			continue
		}
		updateManagedRecordMap(target, inmate.Name, managed)
		changed = true
	}
	if changed && s.Record != nil && s.Project != nil {
		if err := s.Project.SaveRecord(s.Record); err != nil {
			s.Console().Warn("cannot save project record: %v", err)
		}
	}
}

func (s *Session) reconcileMCP(inmates []*plugin.Inmate) {
	servers := s.resolvedMCPServers()
	var target *map[string][]string
	if s.Record != nil {
		target = &s.Record.ManagedMCP
	}
	s.reconcileManagedMap(inmates, target, "MCP servers",
		func(inmate *plugin.Inmate, previous []string) ([]string, bool, error) {
			if inmate.MCP == nil {
				for _, server := range servers {
					if len(server.Inmates) > 0 &&
						server.AppliesTo(inmate.Name, inmate.Inmate.Aliases) {
						s.Console().Warn(
							"the %s inmate does not declare MCP configuration "+
								"support (skipping MCP server %q)",
							inmate.Name, server.Name)
					}
				}
				return nil, false, nil
			}
			managed, err := plugin.ReconcileMCP(
				inmate, s.PersistedHome(inmate), servers, previous)
			return managed, true, err
		})
}

func (s *Session) reconcileInmateJSONPlugins(inmates []*plugin.Inmate) {
	var target *map[string][]string
	if s.Record != nil {
		target = &s.Record.ManagedPlugins
	}
	s.reconcileManagedMap(inmates, target, "plugins",
		func(inmate *plugin.Inmate, previous []string) ([]string, bool, error) {
			if inmate.Plugins == nil || inmate.Plugins.JSONFile == "" {
				return nil, false, nil
			}
			cfg := config.ResolveInmatePlugins(
				s.Config, s.Global, inmate.Name, inmate.Inmate.Aliases)
			if len(cfg.Marketplaces) > 0 {
				s.Console().Warn(
					"%s: marketplaces are not supported for JSON-configured plugins",
					inmate.Name)
			}
			managed, err := plugin.ReconcileJSONPlugins(
				inmate, s.PersistedHome(inmate), cfg.Plugins, previous)
			return managed, true, err
		})
}

func (s *Session) inmatePluginCommands() []signaturedCommand {
	var steps []signaturedCommand
	for _, inmate := range s.Inmates {
		if inmate == nil {
			continue
		}
		cfg := config.ResolveInmatePlugins(
			s.Config, s.Global, inmate.Name, inmate.Inmate.Aliases)
		if len(cfg.Marketplaces) == 0 && len(cfg.Plugins) == 0 {
			continue
		}
		if inmate.Plugins == nil {
			s.Console().Warn(
				"the %s inmate does not declare plugin installation support",
				inmate.Name)
			continue
		}
		if inmate.Plugins.JSONFile != "" {
			continue
		}
		for _, marketplace := range cfg.Marketplaces {
			cmd, err := plugin.FormatMarketplaceCommand(inmate, marketplace)
			if err != nil {
				s.Console().Warn("%s: %v", inmate.Name, err)
				continue
			}
			steps = append(steps, signaturedCommand{
				progress:     fmt.Sprintf("plugin  %s: %s", inmate.Name, cmd),
				command:      cmd,
				signatureKey: inmate.Name + ":" + cmd,
			})
		}
		for _, pluginSpec := range cfg.Plugins {
			cmd, err := plugin.FormatPluginInstallCommand(inmate, pluginSpec)
			if err != nil {
				s.Console().Warn("%s: %v", inmate.Name, err)
				continue
			}
			steps = append(steps, signaturedCommand{
				progress:     fmt.Sprintf("plugin  %s: %s", inmate.Name, cmd),
				command:      cmd,
				signatureKey: inmate.Name + ":" + cmd,
			})
		}
	}
	return steps
}

func (s *Session) runInmatePlugins(ctx context.Context, force bool) error {
	steps := s.inmatePluginCommands()
	if len(steps) == 0 {
		if s.Record != nil && s.Record.InmatePluginsSignature != "" {
			s.Record.InmatePluginsSignature = ""
			if s.Project != nil {
				_ = s.Project.SaveRecord(s.Record)
			}
		}
		return nil
	}
	var target *string
	if s.Record != nil {
		target = &s.Record.InmatePluginsSignature
	}
	return s.runSignaturedCommands(ctx, steps, target, force)
}

package session

import (
	"context"
	"slices"

	"prison/internal/config"
	"prison/internal/plugin"
)

// runSetup saves the signature only when every command succeeds, so a failed
// setup runs again on the next `prison up`.
func (s *Session) runSetup(ctx context.Context, force bool) error {
	commands := s.SetupCommands()
	if len(commands) == 0 {
		return nil
	}
	signature := SetupSignature(commands)
	if !force && s.Record != nil && s.Record.SetupSignature == signature {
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
	for _, line := range commands {
		s.Console().Progress("setup  %s", line)
		status, err := s.runShell(ctx, line, environment, tty)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.Console().Warn("cannot run `%s`: %v", line, err)
			return nil
		}
		if status != 0 {
			s.Console().Warn("`%s` exited %d. The next `prison up` will run it again",
				line, status)
			return nil
		}
	}
	if s.Record != nil {
		s.Record.SetupSignature = signature
		if err := s.Project.SaveRecord(s.Record); err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) RunSetup(ctx context.Context, force bool) error {
	if err := s.runSetup(ctx, force); err != nil {
		return err
	}
	s.reconcileInmateJSONPlugins(s.Inmates)
	s.reconcileMCP(s.Inmates)
	return s.runInmatePlugins(ctx, force)
}

func updateManagedRecordMap(target *map[string][]string, name string, managed []string) {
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

func (s *Session) reconcileMCP(inmates []*plugin.Inmate) {
	servers := config.ResolveMCPServers(s.Config, s.Global)
	changed := false
	for _, inmate := range inmates {
		if inmate == nil {
			continue
		}
		if inmate.MCP == nil {
			for _, server := range servers {
				if len(server.Inmates) > 0 && server.AppliesTo(inmate.Name, inmate.Inmate.Aliases) {
					s.Console().Warn("the %s inmate does not declare MCP configuration support (skipping MCP server %q)",
						inmate.Name, server.Name)
				}
			}
			continue
		}
		var prev []string
		if s.Record != nil && s.Record.ManagedMCP != nil {
			prev = s.Record.ManagedMCP[inmate.Name]
		}
		managed, err := plugin.ReconcileMCP(inmate, s.PersistedHome(inmate), servers, prev)
		if err != nil {
			s.Console().Warn("%s: cannot configure MCP servers: %v", inmate.Name, err)
			continue
		}
		if s.Record == nil || slices.Equal(prev, managed) {
			continue
		}
		updateManagedRecordMap(&s.Record.ManagedMCP, inmate.Name, managed)
		changed = true
	}
	if changed && s.Record != nil && s.Project != nil {
		if err := s.Project.SaveRecord(s.Record); err != nil {
			s.Console().Warn("cannot save project record: %v", err)
		}
	}
}

func (s *Session) reconcileInmateJSONPlugins(inmates []*plugin.Inmate) {
	changed := false
	for _, inmate := range inmates {
		if inmate == nil || inmate.Plugins == nil || inmate.Plugins.JSONFile == "" {
			continue
		}
		cfg := config.ResolveInmatePlugins(s.Config, s.Global, inmate.Name, inmate.Inmate.Aliases)
		if len(cfg.Marketplaces) > 0 {
			s.Console().Warn("%s: marketplaces are not supported for JSON-configured plugins", inmate.Name)
		}
		var prev []string
		if s.Record != nil && s.Record.ManagedPlugins != nil {
			prev = s.Record.ManagedPlugins[inmate.Name]
		}
		managed, err := plugin.ReconcileJSONPlugins(inmate, s.PersistedHome(inmate), cfg.Plugins, prev)
		if err != nil {
			s.Console().Warn("%s: cannot configure plugins: %v", inmate.Name, err)
			continue
		}
		if s.Record == nil || slices.Equal(prev, managed) {
			continue
		}
		updateManagedRecordMap(&s.Record.ManagedPlugins, inmate.Name, managed)
		changed = true
	}
	if changed && s.Record != nil && s.Project != nil {
		if err := s.Project.SaveRecord(s.Record); err != nil {
			s.Console().Warn("cannot save project record: %v", err)
		}
	}
}

type inmatePluginStep struct {
	inmate  string
	command string
}

func (s *Session) inmatePluginCommands() []inmatePluginStep {
	var steps []inmatePluginStep
	for _, inmate := range s.Inmates {
		if inmate == nil {
			continue
		}
		cfg := config.ResolveInmatePlugins(s.Config, s.Global, inmate.Name, inmate.Inmate.Aliases)
		if len(cfg.Marketplaces) == 0 && len(cfg.Plugins) == 0 {
			continue
		}
		if inmate.Plugins == nil {
			s.Console().Warn("the %s inmate does not declare plugin installation support", inmate.Name)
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
			steps = append(steps, inmatePluginStep{inmate: inmate.Name, command: cmd})
		}
		for _, pluginSpec := range cfg.Plugins {
			cmd, err := plugin.FormatPluginInstallCommand(inmate, pluginSpec)
			if err != nil {
				s.Console().Warn("%s: %v", inmate.Name, err)
				continue
			}
			steps = append(steps, inmatePluginStep{inmate: inmate.Name, command: cmd})
		}
	}
	return steps
}

// runInmatePlugins runs declarative `[inmates.<name>]` plugin install commands
// inside the box, caching the signature only when every command succeeds.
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
	raw := make([]string, len(steps))
	for i, step := range steps {
		raw[i] = step.inmate + ":" + step.command
	}
	signature := SetupSignature(raw)
	if !force && s.Record != nil && s.Record.InmatePluginsSignature == signature {
		return nil
	}
	tty := s.Console().StdoutIsTerminal()
	term := ""
	if tty {
		term = s.ResolveTerm(ctx)
	}
	environment, err := s.ExecEnvironment(ctx, nil, term)
	if err != nil {
		return err
	}
	for _, step := range steps {
		s.Console().Progress("plugin  %s: %s", step.inmate, step.command)
		status, err := s.runShell(ctx, step.command, environment, tty)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.Console().Warn("cannot run `%s`: %v", step.command, err)
			return nil
		}
		if status != 0 {
			s.Console().Warn("`%s` exited %d. The next `prison up` will run it again",
				step.command, status)
			return nil
		}
	}
	if s.Record != nil {
		s.Record.InmatePluginsSignature = signature
		if s.Project != nil {
			if err := s.Project.SaveRecord(s.Record); err != nil {
				return err
			}
		}
	}
	return nil
}

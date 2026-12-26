package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"prison/internal/session"
	"prison/internal/ui"
)

func (a *app) addEgressCommands(root *cobra.Command) {
	var boxArgument string
	group := &cobra.Command{
		Use:   "egress",
		Short: "manage allowed egress hosts for this project",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runEgressList(command, boxArgument)
		},
	}
	group.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	group.AddCommand(
		a.newEgressListCommand(),
		a.newEgressAddCommand(),
		a.newEgressRemoveCommand(),
	)
	root.AddCommand(group)
}

func (a *app) newEgressListCommand() *cobra.Command {
	var boxArgument string
	command := &cobra.Command{
		Use:   "list",
		Short: "list allowed egress hosts and their sources",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runEgressList(command, boxArgument)
		},
	}
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	return command
}

func (a *app) newEgressAddCommand() *cobra.Command {
	var temp bool
	var ttl string
	var local bool
	var boxArgument string
	command := &cobra.Command{
		Use:   "add <host...>",
		Short: "allow one or more egress hosts immediately",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runEgressAdd(command, arguments, temp, ttl, local,
				boxArgument)
		},
	}
	command.Flags().BoolVar(&temp, "temp", false,
		"allow only in memory on the running broker without editing prison.toml")
	command.Flags().StringVar(&ttl, "ttl", "",
		"expire a temporary rule after this duration (e.g. 30m, 1h); implies --temp")
	command.Flags().BoolVar(&local, "local", false,
		"save to this machine's project egress-allow file instead of prison.toml")
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	return command
}

func (a *app) newEgressRemoveCommand() *cobra.Command {
	var temp bool
	var local bool
	var boxArgument string
	command := &cobra.Command{
		Use:     "rm <host...>",
		Aliases: []string{"remove"},
		Short:   "remove one or more egress hosts immediately",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runEgressRemove(command, arguments, temp, local,
				boxArgument)
		},
	}
	command.Flags().BoolVar(&temp, "temp", false,
		"remove only from temporary in-memory broker rules")
	command.Flags().BoolVar(&local, "local", false,
		"remove only from this machine's project egress-allow file")
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	return command
}

func (a *app) runEgressAdd(
	command *cobra.Command,
	arguments []string,
	temp bool,
	ttl string,
	local bool,
	boxArgument string,
) error {
	options := session.AddEgressOptions{
		Arguments: arguments,
		Temp:      temp,
		TTL:       ttl,
		Local:     local,
	}
	if err := session.ValidateAddEgressOptions(options); err != nil {
		return err
	}
	ctx, cancel := commandContext()
	defer cancel()
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	target, err := environment.ResolveEgressTarget(boxArgument)
	if err != nil {
		return err
	}
	result, err := target.AddEgress(ctx, options)
	if err != nil {
		return err
	}
	out := environment.Console().OutWriter()
	switch result.Scope {
	case session.EgressScopeTemp:
		if result.TTL != "" {
			fmt.Fprintf(out, "allowed %s temporarily for %s (applied live)\n",
				strings.Join(result.Patterns, ", "), result.TTL)
			return nil
		}
		fmt.Fprintf(out, "allowed %s temporarily (applied live)\n",
			strings.Join(result.Patterns, ", "))
		return nil
	case session.EgressScopeLocal:
		if result.AlreadyPresent {
			fmt.Fprintf(out, "already in %s: %s\n",
				result.TargetPath, strings.Join(result.Patterns, ", "))
			return nil
		}
		fmt.Fprintf(out, "added %s to %s (%s)\n",
			strings.Join(result.Added, ", "), result.TargetPath,
			describeBrokerApplyState(result.AppliedLive))
		return nil
	default:
		if result.AlreadyPresent {
			if result.AppliedLive {
				fmt.Fprintf(out,
					"already in %s: %s (synced with running broker)\n",
					result.TargetPath, strings.Join(result.Patterns, ", "))
				return nil
			}
			fmt.Fprintf(out, "already in %s: %s\n",
				result.TargetPath, strings.Join(result.Patterns, ", "))
			return nil
		}
		fmt.Fprintf(out, "added %s to %s (%s)\n",
			strings.Join(result.Added, ", "), result.TargetPath,
			describeBrokerApplyState(result.AppliedLive))
		return nil
	}
}

func (a *app) runEgressRemove(
	command *cobra.Command,
	arguments []string,
	temp bool,
	local bool,
	boxArgument string,
) error {
	options := session.RemoveEgressOptions{
		Arguments: arguments,
		Temp:      temp,
		Local:     local,
	}
	if err := session.ValidateRemoveEgressOptions(options); err != nil {
		return err
	}
	ctx, cancel := commandContext()
	defer cancel()
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	target, err := environment.ResolveEgressTarget(boxArgument)
	if err != nil {
		return err
	}
	result, err := target.RemoveEgress(ctx, options)
	if err != nil {
		return err
	}
	out := environment.Console().OutWriter()
	if len(result.RemovedFrom) == 0 {
		if len(result.UnremovableNotes) > 0 {
			for _, note := range result.UnremovableNotes {
				fmt.Fprintln(out, note)
			}
			return nil
		}
		fmt.Fprintf(out, "not present in project egress: %s\n",
			strings.Join(result.Patterns, ", "))
		return nil
	}
	fmt.Fprintf(out, "removed %s from %s (%s)\n",
		strings.Join(result.Patterns, ", "),
		strings.Join(result.RemovedFrom, " and "),
		describeBrokerApplyState(result.AppliedLive))
	return nil
}

func (a *app) runEgressList(
	command *cobra.Command, boxArgument string,
) error {
	ctx, cancel := commandContext()
	defer cancel()
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	target, err := environment.ResolveEgressTarget(boxArgument)
	if err != nil {
		return err
	}
	entries, err := target.ListEgress(ctx)
	if err != nil {
		return err
	}
	rows := make([][]string, 0, len(entries)+1)
	rows = append(rows, []string{"PATTERN", "SOURCE"})
	for _, entry := range entries {
		rows = append(rows, []string{
			entry.Pattern,
			strings.Join(entry.Sources, ", "),
		})
	}
	return ui.Table(environment.Console().OutWriter(), rows)
}

func describeBrokerApplyState(live bool) string {
	if live {
		return "applied live"
	}
	return "broker not running; will apply on next `prison up`"
}

package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"prison/internal/broker"
	"prison/internal/broker/brokerlog"
	"prison/internal/broker/control"
	"prison/internal/isolator/machineclient"
	"prison/internal/ui"
	"prison/internal/vault"
)

var brokerLogKinds = []string{
	brokerlog.KindEgress,
	brokerlog.KindInmate,
	brokerlog.KindRoute,
	brokerlog.KindSign,
}

func (a *app) addBrokerCommands(root *cobra.Command) {
	group := &cobra.Command{
		Use:   "broker",
		Short: "manage the credential broker",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runBrokerStatus(command)
		},
	}
	group.AddCommand(
		a.newBrokerStatusCommand(),
		a.newBrokerRestartCommand(),
		a.newBrokerStopCommand(),
		a.newBrokerLogCommand(),
		a.newBrokerServeCommand(),
	)
	root.AddCommand(group)
}

func (a *app) newBrokerStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "show the broker state",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runBrokerStatus(command)
		},
	}
}

func (a *app) newBrokerStopCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "stop the broker",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runBrokerStop(command)
		},
	}
}

func (a *app) newBrokerRestartCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "restart",
		Short: "restart the broker and restore its listeners",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runBrokerRestart(command)
		},
	}
}

func (a *app) newBrokerLogCommand() *cobra.Command {
	var kind string
	var projectID string
	var limit int
	command := &cobra.Command{
		Use:   "log",
		Short: "show the broker request log",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runBrokerLog(command, kind, projectID, limit)
		},
	}
	command.Flags().StringVar(&kind, "kind", "",
		"request kind: {"+strings.Join(brokerLogKinds, "|")+"}")
	command.Flags().StringVar(&projectID, "project", "",
		"show only this project ID")
	command.Flags().IntVar(&limit, "limit", 40,
		"number of recent entries to print")
	return command
}

// newBrokerServeCommand is hidden because `prison up` starts the broker.
func (a *app) newBrokerServeCommand() *cobra.Command {
	return &cobra.Command{
		Use:    "serve",
		Short:  "run the broker in the foreground",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runBrokerServe(command)
		},
	}
}

func (a *app) runBrokerStatus(command *cobra.Command) error {
	ctx, cancel := commandContext()
	defer cancel()
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	out := environment.Console().OutWriter()
	client := environment.BrokerControl()
	socketPath := ""
	if client != nil {
		socketPath = client.SocketPath()
	} else if environment.Root != nil {
		socketPath = environment.Root.BrokerSocket()
	}
	fmt.Fprintf(out, "%-14s %s\n", "socket", socketPath)
	if client == nil || !client.Alive(ctx) {
		fmt.Fprintln(out, "the broker is not running. Run `prison up`")
		return nil
	}
	status, err := client.Status(ctx)
	if err != nil {
		return fmt.Errorf("cannot get the broker status: %w", err)
	}
	fmt.Fprintf(out, "%-14s %s\n", "version",
		formatBrokerVersion(status.Version, environment.Version))
	fmt.Fprintf(out, "%-14s %s\n", "state root", status.StateRoot)
	fmt.Fprintf(out, "%-14s %d\n", "pid", status.PID)
	fmt.Fprintf(out, "%-14s %s\n", "vault", describeVaultState(status.Vault))
	if len(status.Listeners) == 0 {
		fmt.Fprintf(out, "%-14s %s\n", "listeners", "none")
	}
	for _, listener := range status.Listeners {
		fmt.Fprintf(out, "%-14s %s\n", "listener", describeListener(listener))
	}
	fmt.Fprintf(out, "%-14s %d\n", "projects", len(status.Projects))
	if len(status.InmateCredentials) > 0 {
		fmt.Fprintf(out, "%-14s %s\n", "credentials",
			describeBrokerInmateCredentials(status.InmateCredentials))
	} else {
		fmt.Fprintf(out, "%-14s %s\n", "credentials", "none")
	}
	return nil
}

func (a *app) runBrokerStop(command *cobra.Command) error {
	ctx, cancel := commandContext()
	defer cancel()
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	out := environment.Console().OutWriter()
	client := environment.BrokerControl()
	if client == nil || !client.Alive(ctx) {
		fmt.Fprintln(out, "no broker is running")
		return nil
	}
	if err := client.Shutdown(ctx); err != nil {
		return fmt.Errorf("cannot stop the broker: %w", err)
	}
	fmt.Fprintln(out, "the broker is stopping")
	return nil
}

func (a *app) runBrokerRestart(command *cobra.Command) error {
	ctx, cancel := commandContext()
	defer cancel()
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	status, err := environment.RestartBroker(ctx)
	if err != nil {
		return err
	}
	out := environment.Console().OutWriter()
	fmt.Fprintf(out, "restarted the broker (pid %d)\n", status.PID)
	for _, listener := range status.Listeners {
		fmt.Fprintf(out, "%-14s %s\n", "listener", describeListener(listener))
	}
	if vault.Exists(environment.Root.VaultFile()) &&
		status.Vault != control.VaultUnlocked {
		fmt.Fprintln(out, "the vault is locked. Run `prison secret unlock`")
	}
	return nil
}

func (a *app) runBrokerLog(
	command *cobra.Command, kind, projectID string, limit int,
) error {
	if kind != "" && !slices.Contains(brokerLogKinds, kind) {
		return fmt.Errorf("unknown kind %q. The kinds are %s",
			kind, strings.Join(brokerLogKinds, ", "))
	}
	if limit <= 0 {
		return fmt.Errorf("`--limit` must be at least 1")
	}
	ctx, cancel := commandContext()
	defer cancel()
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	entries, err := environment.ReadBrokerLog(ctx, control.LogQuery{
		Kind:    kind,
		Project: projectID,
		Limit:   limit,
	})
	if err != nil {
		return err
	}
	out := environment.Console().OutWriter()
	if len(entries) == 0 {
		fmt.Fprintln(out, "no matching entries")
		return nil
	}
	rows := [][]string{{"TIME", "KIND", "PROJECT", "WHAT", "STATUS"}}
	for _, entry := range entries {
		rows = append(rows, []string{
			formatLogTime(entry.Time),
			entry.Kind,
			shortProjectID(entry.Project),
			describeBrokerLogEntry(entry),
			describeBrokerLogStatus(entry),
		})
	}
	return ui.Table(out, rows)
}

func (a *app) runBrokerServe(command *cobra.Command) error {
	ctx, cancel := commandContext()
	defer cancel()
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	tlsConfig, err := environment.TLSConfig()
	if err != nil {
		return err
	}
	err = broker.Run(ctx, broker.Options{
		Root:                environment.Root,
		Version:             environment.Version,
		BrokerPort:          environment.Overrides.BrokerPort,
		SSHAuthSocket:       environment.GetEnv("SSH_AUTH_SOCK"),
		AllowLoopbackEgress: environment.AllowLoopbackEgress(),
		UpstreamTLSConfig:   tlsConfig,
		DialForward:         machineclient.DialForward,
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

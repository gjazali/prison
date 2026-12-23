package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"prison/internal/broker/brokerlog"
	"prison/internal/broker/control"
	"prison/internal/state"
	"prison/internal/ui"
	"prison/internal/vault"
)

const secretLabelWidth = 12

const secretLogDefaultLimit = 40

const secretLogTimeLayout = "2006-01-02T15:04:05"

func init() {
	registerPassphraseGroup(addSecretCommands)
}

func addSecretCommands(root *cobra.Command, passphrases *passphraseSource) {
	group := &cobra.Command{
		Use:   "secret",
		Short: "manage secrets",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runSecretList(command, passphrases, false)
		},
	}
	passphrases.bindFlag(group)
	group.AddCommand(
		newSecretInitCommand(passphrases),
		newSecretAddCommand(passphrases),
		newSecretListCommand(passphrases),
		newSecretShowCommand(passphrases),
		newSecretRemoveCommand(passphrases),
		newSecretGrantCommand(passphrases),
		newSecretRevokeCommand(),
		newSecretGrantsCommand(),
		newSecretLogCommand(),
		newSecretUnlockCommand(passphrases),
	)
	root.AddCommand(group)
}

func newSecretInitCommand(passphrases *passphraseSource) *cobra.Command {
	return &cobra.Command{
		Use:   "init",
		Short: "create the vault",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runSecretInit(command, passphrases)
		},
	}
}

func newSecretAddCommand(passphrases *passphraseSource) *cobra.Command {
	options := &secretAddOptions{}
	command := &cobra.Command{
		Use:   "add <name>",
		Short: "add or replace a secret",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			options.name = arguments[0]
			return runSecretAdd(command, passphrases, options)
		},
	}
	addSecretAddFlags(command, options)
	return command
}

func newSecretListCommand(passphrases *passphraseSource) *cobra.Command {
	var asJSON bool
	command := &cobra.Command{
		Use:   "list",
		Short: "list the secrets in the vault",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runSecretList(command, passphrases, asJSON)
		},
	}
	command.Flags().BoolVar(&asJSON, "json", false,
		"print as JSON")
	return command
}

func newSecretShowCommand(passphrases *passphraseSource) *cobra.Command {
	var asJSON bool
	command := &cobra.Command{
		Use:   "show <name>",
		Short: "show a secret without its value",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return runSecretShow(command, passphrases, arguments[0], asJSON)
		},
	}
	command.Flags().BoolVar(&asJSON, "json", false,
		"print as JSON")
	return command
}

func newSecretRemoveCommand(passphrases *passphraseSource) *cobra.Command {
	return &cobra.Command{
		Use:   "rm <name>",
		Short: "remove a secret",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return runSecretRemove(command, passphrases, arguments[0])
		},
	}
}

func newSecretGrantCommand(passphrases *passphraseSource) *cobra.Command {
	var boxArgument string
	command := &cobra.Command{
		Use:   "grant <name>",
		Short: "let this project use a secret",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return runSecretGrant(command, passphrases, arguments[0],
				boxArgument)
		},
	}
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	return command
}

func newSecretRevokeCommand() *cobra.Command {
	var boxArgument string
	command := &cobra.Command{
		Use:   "revoke <name>",
		Short: "revoke a secret from this project",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return runSecretRevoke(arguments[0], boxArgument)
		},
	}
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	return command
}

func newSecretGrantsCommand() *cobra.Command {
	var boxArgument string
	command := &cobra.Command{
		Use:   "grants",
		Short: "show the secrets granted to this project",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runSecretGrants(boxArgument)
		},
	}
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	return command
}

func newSecretLogCommand() *cobra.Command {
	options := &secretLogOptions{}
	command := &cobra.Command{
		Use:   "log [name]",
		Short: "show recent uses of this project's secrets",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			if len(arguments) == 1 && options.secretName == "" {
				options.secretName = arguments[0]
			}
			return runSecretLog(options)
		},
	}
	flags := command.Flags()
	flags.BoolVar(&options.allProjects, "all", false,
		"show uses for all projects")
	flags.StringVar(&options.secretName, "secret", "",
		"show uses of one secret")
	flags.IntVar(&options.limit, "limit", secretLogDefaultLimit,
		"number of entries to show")
	flags.StringVar(&options.boxArgument, "box", "",
		"target box name, slug, or project id")
	return command
}

func newSecretUnlockCommand(passphrases *passphraseSource) *cobra.Command {
	return &cobra.Command{
		Use:   "unlock",
		Short: "unlock the vault in the running broker",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runSecretUnlock(command, passphrases)
		},
	}
}

type secretAddOptions struct {
	name             string
	mode             string
	description      string
	fromEnvironment  string
	upstream         string
	pathPrefix       string
	header           string
	headerPrefix     string
	baseURLVariable  string
	tokenVariable    string
	tokenPlaceholder string
	methods          string
	rateLimit        int
	intercept        bool
	algorithm        string
	fingerprint      string
	namespace        string
	variable         string
}

func addSecretAddFlags(command *cobra.Command, options *secretAddOptions) {
	flags := command.Flags()
	flags.StringVar(&options.mode, "mode", "",
		"mode: {route|sign|expose}")
	flags.StringVar(&options.description, "description", "",
		"what the secret is for")
	flags.StringVar(&options.fromEnvironment, "from-environment", "",
		"read the value from this environment variable")
	flags.StringVar(&options.upstream, "upstream", "",
		"for `route`: the host to forward to")
	flags.StringVar(&options.pathPrefix, "path-prefix", "/",
		"for `route`: forward only this path")
	flags.StringVar(&options.header, "header", "Authorization",
		"for `route`: the header for the credential")
	flags.StringVar(&options.headerPrefix, "header-prefix", "",
		"for `route`: the text before the credential, such as \"Bearer \"")
	flags.StringVar(&options.baseURLVariable, "base-url-variable", "",
		"for `route`: the base URL variable set in the box")
	flags.StringVar(&options.tokenVariable, "token-variable", "",
		"for `route`: a dummy credential variable set in the box")
	flags.StringVar(&options.tokenPlaceholder, "token-placeholder", "",
		"for `route`: the value of `--token-variable`")
	flags.StringVar(&options.methods, "methods", "",
		"for `route`: comma-separated methods to allow. Default is any")
	flags.IntVar(&options.rateLimit, "rate-limit", 0,
		"for `route`: requests per minute. Default is none")
	flags.BoolVar(&options.intercept, "intercept", false,
		"for `route`: workaround for in-code hostname pinning")
	flags.StringVar(&options.algorithm, "algorithm", vault.AlgorithmSSHAgent,
		"for `sign`: the signing algorithm")
	flags.StringVar(&options.fingerprint, "fingerprint", "",
		"for `sign`: the fingerprint of the SSH agent key")
	flags.StringVar(&options.namespace, "namespace", "git",
		"for `sign`: the SSH signature namespace")
	flags.StringVar(&options.variable, "variable", "",
		"for `expose`: the variable for the value in the box")
	_ = command.MarkFlagRequired("mode")
}

type secretLogOptions struct {
	allProjects bool
	secretName  string
	limit       int
	boxArgument string
}

func runSecretInit(command *cobra.Command, passphrases *passphraseSource) error {
	environment, err := loadEnvironmentFor(command)
	if err != nil {
		return err
	}
	path := environment.Root.VaultFile()
	if vault.Exists(path) {
		return fmt.Errorf("a vault exists at %s", path)
	}
	passphrase, err := passphrases.prompt(environment.Console(), "new vault passphrase: ")
	if err != nil {
		return err
	}
	again, err := passphrases.prompt(environment.Console(), "vault passphrase again: ")
	if err != nil {
		return err
	}
	if passphrase != again {
		return errors.New("the passphrases do not match")
	}
	if passphrase == "" {
		return errors.New("the passphrase is empty")
	}
	created, err := vault.Create(path, passphrase)
	if err != nil {
		return err
	}
	created.Lock()
	syncBrokerVault(environment.Root, passphrase)
	fmt.Fprintf(command.OutOrStdout(), "created %s\n", path)
	return nil
}

func runSecretAdd(command *cobra.Command, passphrases *passphraseSource, options *secretAddOptions) error {
	environment, err := loadEnvironmentFor(command)
	if err != nil {
		return err
	}
	opened, passphrase, err := passphrases.openVaultWithPassphrase(environment.Root, environment.Console())
	if err != nil {
		return err
	}
	defer opened.Lock()
	secret, err := options.record()
	if err != nil {
		return err
	}
	if err := vault.ValidateSecret(secret); err != nil {
		return err
	}
	replaced, err := opened.PutSecret(secret)
	if err != nil {
		return err
	}
	syncBrokerVault(environment.Root, passphrase)
	if !replaced {
		fmt.Printf("added %s (%s)\n", secret.Name, describeSecret(secret))
		return nil
	}
	fmt.Printf("replaced %s (%s)\n", secret.Name, describeSecret(secret))
	return nil
}

func (options *secretAddOptions) record() (*vault.Secret, error) {
	secret := &vault.Secret{
		Name:        options.name,
		Description: options.description,
		Mode:        options.mode,
		Created:     time.Now(),
	}
	switch options.mode {
	case vault.ModeRoute:
		secret.Route = options.routeSpec()
	case vault.ModeSign:
		secret.Sign = options.signSpec()
	case vault.ModeExpose:
		secret.Expose = &vault.ExposeSpec{Variable: options.variable}
	default:
		return nil, fmt.Errorf("unknown mode %q. Use route, sign, or expose",
			options.mode)
	}
	if !options.holdsItsOwnValue() {
		return secret, nil
	}
	value, err := options.readValue()
	if err != nil {
		return nil, err
	}
	secret.Value = value
	return secret, nil
}

func (options *secretAddOptions) routeSpec() *vault.RouteSpec {
	var methods []string
	if options.methods != "" {
		methods = strings.Split(options.methods, ",")
	}
	return &vault.RouteSpec{
		Upstream:         options.upstream,
		PathPrefix:       options.pathPrefix,
		Header:           options.header,
		Prefix:           options.headerPrefix,
		BaseURLVariable:  options.baseURLVariable,
		TokenVariable:    options.tokenVariable,
		TokenPlaceholder: options.tokenPlaceholder,
		Methods:          methods,
		RateLimit:        options.rateLimit,
		Intercept:        options.intercept,
	}
}

func (options *secretAddOptions) signSpec() *vault.SignSpec {
	return &vault.SignSpec{
		Algorithm:   options.algorithm,
		Fingerprint: options.fingerprint,
		Namespace:   options.namespace,
		RateLimit:   options.rateLimit,
	}
}

func (options *secretAddOptions) holdsItsOwnValue() bool {
	return options.mode != vault.ModeSign ||
		options.algorithm != vault.AlgorithmSSHAgent
}

func (options *secretAddOptions) readValue() (string, error) {
	value, err := options.readValueFromItsSource()
	if err != nil {
		return "", err
	}
	if value == "" {
		return "", errors.New("no value. Pipe it in or use `--from-environment`")
	}
	return value, nil
}

// readValueFromItsSource reads all of stdin so that a multi-line key stays
// whole.
func (options *secretAddOptions) readValueFromItsSource() (string, error) {
	if options.fromEnvironment != "" {
		value := os.Getenv(options.fromEnvironment)
		if value == "" {
			return "", fmt.Errorf("%s is not set", options.fromEnvironment)
		}
		return value, nil
	}
	if ui.StdinIsTerminal() {
		return ui.ReadSecret("value: ")
	}
	piped, err := io.ReadAll(os.Stdin)
	if err != nil {
		return "", fmt.Errorf(
			"cannot read the value from standard input: %w", err)
	}
	return strings.TrimSuffix(string(piped), "\n"), nil
}

func runSecretList(command *cobra.Command, passphrases *passphraseSource, asJSON bool) error {
	environment, err := loadEnvironmentFor(command)
	if err != nil {
		return err
	}
	opened, err := passphrases.openVault(environment.Root, environment.Console())
	if err != nil {
		return err
	}
	defer opened.Lock()
	secrets, err := opened.Secrets()
	if err != nil {
		return err
	}
	if asJSON {
		return printSecretsAsJSON(secrets)
	}
	if len(secrets) == 0 {
		fmt.Println("no secrets. Run `prison secret add <name>`")
		return nil
	}
	grantingBySecret, err := secretGrantingProjects(environment.Root)
	if err != nil {
		return err
	}
	rows := [][]string{{"NAME", "MODE", "DETAIL", "PROJECTS"}}
	for _, secret := range secrets {
		rows = append(rows, []string{
			secret.Name,
			secret.Mode,
			describeSecret(secret),
			strconv.Itoa(len(grantingBySecret[secret.Name])),
		})
	}
	return ui.Table(os.Stdout, rows)
}

func runSecretShow(command *cobra.Command, passphrases *passphraseSource, name string, asJSON bool) error {
	environment, err := loadEnvironmentFor(command)
	if err != nil {
		return err
	}
	opened, err := passphrases.openVault(environment.Root, environment.Console())
	if err != nil {
		return err
	}
	defer opened.Lock()
	secret, found, err := opened.Secret(name)
	if err != nil {
		return err
	}
	if !found {
		return secretNotFoundError(name)
	}
	if asJSON {
		return printSecretJSON(secretWithDigestedValue(secret))
	}
	grantingBySecret, err := secretGrantingProjects(environment.Root)
	if err != nil {
		return err
	}
	granting := grantingBySecret[name]
	fmt.Println(describeSecretRecord(secret))
	fmt.Println(secretLine("granted to", "%s", describeGrantingProjects(granting)))
	return nil
}

func runSecretRemove(command *cobra.Command, passphrases *passphraseSource, name string) error {
	environment, err := loadEnvironmentFor(command)
	if err != nil {
		return err
	}
	opened, passphrase, err := passphrases.openVaultWithPassphrase(environment.Root, environment.Console())
	if err != nil {
		return err
	}
	defer opened.Lock()
	grantingBySecret, err := secretGrantingProjects(environment.Root)
	if err != nil {
		return err
	}
	granting := grantingBySecret[name]
	removed, err := opened.DeleteSecret(name)
	if err != nil {
		return err
	}
	if !removed {
		return secretNotFoundError(name)
	}
	syncBrokerVault(environment.Root, passphrase)
	fmt.Printf("removed %s\n", name)
	switch len(granting) {
	case 0:
	case 1:
		fmt.Println("1 project still has a grant for it")
	default:
		fmt.Printf("%d projects still have a grant for it\n", len(granting))
	}
	return nil
}

func runSecretGrant(command *cobra.Command, passphrases *passphraseSource,
	name, boxArgument string) error {
	environment, err := loadEnvironmentFor(command)
	if err != nil {
		return err
	}
	project, err := environment.ResolveBoxArgument(boxArgument)
	if err != nil {
		return err
	}
	opened, passphrase, err := passphrases.openVaultWithPassphrase(environment.Root, environment.Console())
	if err != nil {
		return err
	}
	defer opened.Lock()
	secret, found, err := opened.Secret(name)
	if err != nil {
		return err
	}
	if !found {
		return secretNotFoundError(name)
	}
	granted, err := project.Grants()
	if err != nil {
		return err
	}
	if slices.Contains(granted, name) {
		ui.Progress("%s is granted to this project", name)
	} else {
		if err := project.SetGrants(append(granted, name)); err != nil {
			return err
		}
		ui.Progress("granted %s to %s", name, project.ID)
	}
	syncBrokerVault(environment.Root, passphrase)
	fmt.Println(ui.Indent(describeSecretRecord(secret), "  "))
	if secret.Mode == vault.ModeExpose {
		ui.Warn("the box can read this secret as a variable")
	}
	ui.Progress("run `prison up` to apply it")
	return nil
}

func runSecretRevoke(name, boxArgument string) error {
	environment, err := loadEnvironment()
	if err != nil {
		return err
	}
	project, err := environment.ResolveBoxArgument(boxArgument)
	if err != nil {
		return err
	}
	granted, err := project.Grants()
	if err != nil {
		return err
	}
	if !slices.Contains(granted, name) {
		return fmt.Errorf("%s is not granted to this project. "+
			"Run `prison secret grants`", name)
	}
	remaining := slices.DeleteFunc(granted, func(existing string) bool {
		return existing == name
	})
	if err := project.SetGrants(remaining); err != nil {
		return err
	}
	reloadRunningBroker(environment.Root)
	ui.Progress("revoked %s from %s", name, project.ID)
	ui.Warn("running processes keep an exposed value. Restart the session")
	return nil
}

func runSecretGrants(boxArgument string) error {
	environment, err := loadEnvironment()
	if err != nil {
		return err
	}
	project, err := environment.ResolveBoxArgument(boxArgument)
	if err != nil {
		return err
	}
	granted, err := project.Grants()
	if err != nil {
		return err
	}
	if len(granted) == 0 {
		fmt.Println("no secret is granted to this project")
		return nil
	}
	fmt.Printf("granted to %s\n", project.ID)
	for _, name := range granted {
		fmt.Printf("  %s\n", name)
	}
	return nil
}

func runSecretLog(options *secretLogOptions) error {
	if options.allProjects && strings.TrimSpace(options.boxArgument) != "" {
		return errors.New("cannot combine `--all` with `--box`")
	}
	ctx, cancel := commandContext()
	defer cancel()
	environment, err := loadEnvironment()
	if err != nil {
		return err
	}
	projectID := ""
	if !options.allProjects {
		project, err := environment.ResolveBoxArgument(options.boxArgument)
		if err != nil {
			return err
		}
		projectID = project.ID
	}
	entries, err := readSecretLogEntries(
		ctx, environment.Root, projectID, options.secretName)
	if err != nil {
		return err
	}
	entries = entriesNamingASecret(entries)
	if len(entries) == 0 {
		fmt.Println("no secret uses")
		return nil
	}
	if options.limit > 0 && len(entries) > options.limit {
		entries = entries[len(entries)-options.limit:]
	}
	rows := [][]string{{"TIME", "WHERE", "SECRET", "WHAT", "STATUS"}}
	for _, entry := range entries {
		rows = append(rows, []string{
			formatSecretLogTime(entry.Time),
			entry.Kind,
			entry.Secret,
			describeSecretLogEntry(entry),
			formatSecretLogStatus(entry.Status),
		})
	}
	return ui.Table(os.Stdout, rows)
}

// runSecretUnlock unlocks the vault in the broker until the broker stops.
func runSecretUnlock(command *cobra.Command, passphrases *passphraseSource) error {
	ctx, cancel := commandContext()
	defer cancel()
	environment, err := loadEnvironmentFor(command)
	if err != nil {
		return err
	}
	if !vault.Exists(environment.Root.VaultFile()) {
		return missingSecretVaultError(environment.Root.VaultFile())
	}
	client := control.NewClient(environment.Root.BrokerSocket())
	if !client.Alive(ctx) {
		return errors.New("the broker is not running. Run `prison up`")
	}
	passphrase, err := passphrases.prompt(environment.Console(), "vault passphrase: ")
	if err != nil {
		return err
	}
	if err := client.Unlock(ctx, passphrase); err != nil {
		return err
	}
	environment.Console().Progress("the vault is unlocked")
	return nil
}

func readSecretLogEntries(ctx context.Context, root *state.Root,
	projectID, secretName string) ([]brokerlog.Entry, error) {
	client := control.NewClient(root.BrokerSocket())
	if client.Alive(ctx) {
		return client.Log(ctx, control.LogQuery{
			Project: projectID,
			Secret:  secretName,
		})
	}
	return brokerlog.Read(root.BrokerLog(), brokerlog.Filter{
		Project: projectID,
		Secret:  secretName,
	})
}

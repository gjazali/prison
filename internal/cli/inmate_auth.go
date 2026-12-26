package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"prison/internal/plugin"
	"prison/internal/session"
	"prison/internal/state"
	"prison/internal/ui"
	"prison/internal/vault"
)

func (a *app) newInmateAuthCommand() *cobra.Command {
	group := &cobra.Command{
		Use:   "auth",
		Short: "manage inmate login credentials in the vault",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runInmateAuthList(command, false)
		},
	}
	a.passphrases.bindFlag(group)
	group.AddCommand(
		a.newInmateAuthSetCommand(),
		a.newInmateAuthListCommand(),
		a.newInmateAuthRemoveCommand(),
		a.newInmateAuthUseCommand(),
		a.newInmateAuthInBoxCommand(),
		a.newInmateAuthClearCommand(),
	)
	return group
}

type inmateAuthSetOptions struct {
	inmate                      string
	profile                     string
	variable                    string
	fromEnvironment             string
	tokenURL                    string
	clientID                    string
	clientSecretFromEnvironment string
}

func (a *app) newInmateAuthSetCommand() *cobra.Command {
	options := &inmateAuthSetOptions{}
	command := &cobra.Command{
		Use:   "set <inmate>",
		Short: "store or replace an inmate credential",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			options.inmate = arguments[0]
			return a.runInmateAuthSet(command, options)
		},
	}
	flags := command.Flags()
	flags.StringVar(&options.profile, "profile", vault.DefaultInmateProfile,
		"credential profile name, such as \"work\"")
	flags.StringVar(&options.variable, "variable", "",
		"credential variable from the inmate's manifest")
	flags.StringVar(&options.fromEnvironment, "from-environment", "",
		"read the value from this host environment variable")
	flags.StringVar(&options.tokenURL, "token-url", "",
		"OAuth token endpoint for a refresh token")
	flags.StringVar(&options.clientID, "client-id", "",
		"OAuth client ID for a refresh token")
	flags.StringVar(&options.clientSecretFromEnvironment,
		"client-secret-from-environment", "",
		"read the OAuth client secret from this host environment variable")
	return command
}

func (a *app) newInmateAuthListCommand() *cobra.Command {
	var asJSON bool
	command := &cobra.Command{
		Use:   "list",
		Short: "list stored inmate credentials",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runInmateAuthList(command, asJSON)
		},
	}
	command.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
	return command
}

type inmateAuthRemoveOptions struct {
	inmate   string
	profile  string
	variable string
}

func (a *app) newInmateAuthRemoveCommand() *cobra.Command {
	options := &inmateAuthRemoveOptions{}
	command := &cobra.Command{
		Use:   "rm <inmate>",
		Short: "remove stored credentials for an inmate",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			options.inmate = arguments[0]
			return a.runInmateAuthRemove(command, options)
		},
	}
	flags := command.Flags()
	flags.StringVar(&options.profile, "profile", vault.DefaultInmateProfile,
		"credential profile name")
	flags.StringVar(&options.variable, "variable", "",
		"remove only this credential variable")
	return command
}

func (a *app) newInmateAuthUseCommand() *cobra.Command {
	var boxArgument string
	command := &cobra.Command{
		Use:   "use <inmate> <profile>",
		Short: "select a credential profile for this project",
		Args:  cobra.ExactArgs(2),
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runInmateAuthUse(
				command, arguments[0], arguments[1], boxArgument)
		},
	}
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	return command
}

func (a *app) newInmateAuthInBoxCommand() *cobra.Command {
	var boxArgument string
	command := &cobra.Command{
		Use:   "in-box <inmate>",
		Short: "log in to an inmate directly inside this project's box",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runInmateAuthInBox(command, arguments[0], boxArgument)
		},
	}
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	return command
}

func (a *app) newInmateAuthClearCommand() *cobra.Command {
	var boxArgument string
	command := &cobra.Command{
		Use:   "clear <inmate>",
		Short: "revert this project to the default profile for an inmate",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runInmateAuthClear(command, arguments[0], boxArgument)
		},
	}
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	return command
}

func (a *app) runInmateAuthSet(
	command *cobra.Command, options *inmateAuthSetOptions,
) error {
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	console := environment.Console()
	inmate, err := environment.Registry.Get(options.inmate)
	if err != nil {
		return fmt.Errorf("%w. Run `prison inmate list`", err)
	}
	if inmate.Auth == nil || len(inmate.Auth.Credentials) == 0 {
		return fmt.Errorf("the %s inmate has no [auth] configuration",
			inmate.Name)
	}
	profile := options.profile
	if profile == "" {
		profile = vault.DefaultInmateProfile
	}
	if err := vault.ValidateInmateProfile(profile); err != nil {
		return err
	}
	variable, err := resolveInmateCredentialVariable(
		console, inmate, options.variable, options.fromEnvironment)
	if err != nil {
		return err
	}
	spec := findInmateCredentialSpec(inmate, variable)
	oauthSpec, err := resolveInmateOAuthSpec(environment, spec, options)
	if err != nil {
		return err
	}
	opened, passphrase, err := a.passphrases.openVaultWithPassphrase(
		environment.Root, console)
	if err != nil {
		return err
	}
	defer opened.Lock()

	value, err := readInmateCredentialValue(
		environment, variable, options.fromEnvironment)
	if err != nil {
		return err
	}
	credential := &vault.InmateCredential{
		Inmate:   inmate.Name,
		Profile:  profile,
		Variable: variable,
		Value:    value,
		OAuth:    oauthSpec,
		Created:  time.Now(),
	}
	replaced, err := opened.PutInmateCredential(credential)
	if err != nil {
		return err
	}
	ctx, cancel := commandContext()
	defer cancel()
	environment.SyncBrokerVault(ctx, passphrase)
	verb := "saved"
	if replaced {
		verb = "replaced"
	}
	out := console.OutWriter()
	if profile == vault.DefaultInmateProfile {
		fmt.Fprintf(out, "%s %s credential (%s)\n",
			verb, inmate.Name, variable)
		return nil
	}
	fmt.Fprintf(out, "%s %s credential (%s, profile %s)\n",
		verb, inmate.Name, variable, profile)
	return nil
}

func resolveInmateCredentialVariable(
	console *ui.Console,
	inmate *plugin.Inmate,
	requested, fromEnvironment string,
) (string, error) {
	accepted := inmateCredentialNames(inmate)
	if requested != "" {
		for _, candidate := range accepted {
			if candidate == requested {
				return requested, nil
			}
		}
		return "", fmt.Errorf(
			"%s is not a credential of the %s inmate. Use %s",
			requested, inmate.Name, strings.Join(accepted, " or "))
	}
	if len(accepted) == 1 {
		return accepted[0], nil
	}
	if fromEnvironment != "" {
		for _, candidate := range accepted {
			if candidate == fromEnvironment {
				return candidate, nil
			}
		}
	}
	if !console.StdinIsTerminal() {
		return "", fmt.Errorf(
			"the %s inmate accepts %s. Pass `--variable`",
			inmate.Name, strings.Join(accepted, " or "))
	}
	return newLinePrompter(console).choose(
		fmt.Sprintf("credential variable for %s:", inmate.Name), accepted)
}

func inmateCredentialNames(inmate *plugin.Inmate) []string {
	names := make([]string, 0, len(inmate.Auth.Credentials))
	for _, credential := range inmate.Auth.Credentials {
		names = append(names, credential.Variable)
	}
	return names
}

func findInmateCredentialSpec(
	inmate *plugin.Inmate, variable string,
) plugin.Credential {
	for _, credential := range inmate.Auth.Credentials {
		if credential.Variable == variable {
			return credential
		}
	}
	return plugin.Credential{}
}

func resolveInmateOAuthSpec(
	environment *session.Environment,
	spec plugin.Credential,
	options *inmateAuthSetOptions,
) (*vault.InmateOAuthSpec, error) {
	isOAuth := spec.TokenURL != "" || options.tokenURL != "" ||
		options.clientID != "" || options.clientSecretFromEnvironment != ""
	if !isOAuth {
		return nil, nil
	}
	tokenURL := options.tokenURL
	if tokenURL == "" {
		tokenURL = spec.TokenURL
	}
	if tokenURL == "" {
		return nil, errors.New("OAuth credentials need `--token-url`")
	}
	if err := vault.ValidateOAuthTokenURL(tokenURL); err != nil {
		return nil, err
	}
	console := environment.Console()
	clientID := options.clientID
	if clientID == "" {
		clientID = spec.ClientID
	}
	if clientID == "" && console.StdinIsTerminal() {
		line, err := newLinePrompter(console).line(
			"OAuth client ID (optional): ")
		if err != nil {
			return nil, fmt.Errorf("cannot read input: %w", err)
		}
		clientID = line
	}
	clientSecret := ""
	if options.clientSecretFromEnvironment != "" {
		clientSecret = environment.GetEnv(options.clientSecretFromEnvironment)
		if clientSecret == "" {
			return nil, fmt.Errorf("%s is not set",
				options.clientSecretFromEnvironment)
		}
	} else if console.StdinIsTerminal() {
		secret, err := console.ReadSecret("OAuth client secret (optional): ")
		if err != nil {
			return nil, err
		}
		clientSecret = secret
	}
	return &vault.InmateOAuthSpec{
		TokenURL:     tokenURL,
		ClientID:     clientID,
		ClientSecret: clientSecret,
	}, nil
}

func readInmateCredentialValue(
	environment *session.Environment, variable, fromEnvironment string,
) (string, error) {
	if fromEnvironment != "" {
		value := environment.GetEnv(fromEnvironment)
		if value == "" {
			return "", fmt.Errorf("%s is not set", fromEnvironment)
		}
		return value, nil
	}
	console := environment.Console()
	if console.StdinIsTerminal() {
		value, err := console.ReadSecret(variable + " value: ")
		if err != nil {
			return "", err
		}
		if value == "" {
			return "", errors.New("no value given")
		}
		return value, nil
	}
	piped, err := io.ReadAll(console.InReader())
	if err != nil {
		return "", fmt.Errorf(
			"cannot read the value from standard input: %w", err)
	}
	value := strings.TrimSuffix(string(piped), "\n")
	if value == "" {
		return "", errors.New("no value. Pipe it in or use `--from-environment`")
	}
	return value, nil
}

type inmateCredentialJSON struct {
	Inmate   string    `json:"inmate"`
	Profile  string    `json:"profile"`
	Variable string    `json:"variable"`
	OAuth    bool      `json:"oauth,omitempty"`
	TokenURL string    `json:"token_url,omitempty"`
	Digest   string    `json:"digest"`
	Created  time.Time `json:"created"`
}

func (a *app) runInmateAuthList(command *cobra.Command, asJSON bool) error {
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	console := environment.Console()
	opened, err := a.passphrases.openVault(environment.Root, console)
	if err != nil {
		return err
	}
	defer opened.Lock()

	credentials, err := opened.InmateCredentials()
	if err != nil {
		return err
	}
	out := console.OutWriter()
	if asJSON {
		items := make([]inmateCredentialJSON, 0, len(credentials))
		for _, credential := range credentials {
			item := inmateCredentialJSON{
				Inmate:   credential.Inmate,
				Profile:  credential.Profile,
				Variable: credential.Variable,
				Digest:   vault.Digest(credential.Value),
				Created:  credential.Created,
			}
			if credential.OAuth != nil {
				item.OAuth = true
				item.TokenURL = credential.OAuth.TokenURL
			}
			items = append(items, item)
		}
		encoded, err := json.MarshalIndent(items, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(out, string(encoded))
		return nil
	}
	if len(credentials) == 0 {
		fmt.Fprintln(out,
			"no inmate credentials. Run `prison inmate auth set <inmate>`")
		return nil
	}
	boundProjects, err := inmateProfileProjects(environment.Root)
	if err != nil {
		return err
	}
	rows := [][]string{
		{"INMATE", "PROFILE", "VARIABLE", "TYPE", "DIGEST", "PROJECTS"},
	}
	for _, credential := range credentials {
		projectsColumn := "(default)"
		if credential.Profile != vault.DefaultInmateProfile {
			key := inmateProfileKey(credential.Inmate, credential.Profile)
			projectsColumn = strconv.Itoa(len(boundProjects[key]))
		}
		kind := "static"
		if credential.OAuth != nil {
			kind = "oauth"
		}
		rows = append(rows, []string{
			credential.Inmate,
			credential.Profile,
			credential.Variable,
			kind,
			vault.Digest(credential.Value),
			projectsColumn,
		})
	}
	return ui.Table(out, rows)
}

func (a *app) runInmateAuthRemove(
	command *cobra.Command, options *inmateAuthRemoveOptions,
) error {
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	console := environment.Console()
	inmateName := options.inmate
	if resolved, err := environment.Registry.Get(options.inmate); err == nil {
		inmateName = resolved.Name
	}
	profile := options.profile
	if profile == "" {
		profile = vault.DefaultInmateProfile
	}
	if err := vault.ValidateInmateProfile(profile); err != nil {
		return err
	}
	opened, passphrase, err := a.passphrases.openVaultWithPassphrase(
		environment.Root, console)
	if err != nil {
		return err
	}
	defer opened.Lock()

	ctx, cancel := commandContext()
	defer cancel()
	out := console.OutWriter()
	if options.variable != "" {
		removed, err := opened.DeleteInmateCredential(
			inmateName, profile, options.variable)
		if err != nil {
			return err
		}
		if !removed {
			return fmt.Errorf("no %s credential for %s in profile %q",
				options.variable, inmateName, profile)
		}
		environment.SyncBrokerVault(ctx, passphrase)
		fmt.Fprintf(out, "removed %s credential (%s, profile %s)\n",
			inmateName, options.variable, profile)
	} else {
		count, err := opened.DeleteInmateProfileCredentials(
			inmateName, profile)
		if err != nil {
			return err
		}
		if count == 0 {
			return fmt.Errorf("no credentials for %s in profile %q",
				inmateName, profile)
		}
		environment.SyncBrokerVault(ctx, passphrase)
		if profile == vault.DefaultInmateProfile {
			fmt.Fprintf(out, "removed %s credentials\n", inmateName)
		} else {
			fmt.Fprintf(out, "removed %s credentials (profile %s)\n",
				inmateName, profile)
		}
	}

	if profile != vault.DefaultInmateProfile {
		hasProfile, err := vaultHasInmateProfile(opened, inmateName, profile)
		if err != nil {
			return err
		}
		if !hasProfile {
			if bound, err := inmateProfileProjects(environment.Root); err == nil {
				count := len(bound[inmateProfileKey(inmateName, profile)])
				switch count {
				case 0:
				case 1:
					fmt.Fprintln(out, "1 project still uses this profile")
				default:
					fmt.Fprintf(out,
						"%d projects still use this profile\n", count)
				}
			}
		}
	}
	return nil
}

func (a *app) runInmateAuthUse(
	command *cobra.Command, inmateArg, profile, boxArgument string,
) error {
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	console := environment.Console()
	inmate, err := environment.Registry.Get(inmateArg)
	if err != nil {
		return fmt.Errorf("%w. Run `prison inmate list`", err)
	}
	if inmate.Auth == nil || len(inmate.Auth.Credentials) == 0 {
		return fmt.Errorf("the %s inmate has no [auth] configuration",
			inmate.Name)
	}
	if profile == vault.InBoxInmateProfile {
		return fmt.Errorf(
			"%q is reserved for in-box login. Run `prison inmate auth in-box %s`",
			profile, inmate.Name)
	}
	if err := vault.ValidateInmateProfile(profile); err != nil {
		return err
	}
	project, err := environment.ResolveBoxArgument(boxArgument)
	if err != nil {
		return err
	}
	previousProfiles, _ := project.InmateAuthProfiles()
	wasInBox := previousProfiles[inmate.Name] == vault.InBoxInmateProfile
	if profile != vault.DefaultInmateProfile {
		opened, err := a.passphrases.openVault(environment.Root, console)
		if err != nil {
			return err
		}
		hasProfile, err := vaultHasInmateProfile(opened, inmate.Name, profile)
		opened.Lock()
		if err != nil {
			return err
		}
		if !hasProfile {
			return fmt.Errorf(
				"no credential for %s in profile %q. "+
					"Run `prison inmate auth set %s --profile %s`",
				inmate.Name, profile, inmate.Name, profile)
		}
	}
	if err := project.SetInmateAuthProfile(inmate.Name, profile); err != nil {
		return err
	}
	ctx, cancel := commandContext()
	defer cancel()
	environment.ReloadRunningBroker(ctx)
	suffix := ""
	if wasInBox {
		suffix = ". Run `prison up` to apply"
	}
	if profile == vault.DefaultInmateProfile {
		console.Progress("using default profile for %s in %s%s",
			inmate.Name, project.ID, suffix)
		return nil
	}
	console.Progress("using profile %s for %s in %s%s",
		profile, inmate.Name, project.ID, suffix)
	return nil
}

func (a *app) runInmateAuthInBox(
	command *cobra.Command, inmateArg, boxArgument string,
) error {
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	console := environment.Console()
	inmate, err := environment.Registry.Get(inmateArg)
	if err != nil {
		return fmt.Errorf("%w. Run `prison inmate list`", err)
	}
	if inmate.Auth == nil {
		return fmt.Errorf("the %s inmate has no [auth] configuration",
			inmate.Name)
	}
	project, err := environment.ResolveBoxArgument(boxArgument)
	if err != nil {
		return err
	}
	if err := project.SetInmateAuthProfile(
		inmate.Name, vault.InBoxInmateProfile); err != nil {
		return err
	}
	ctx, cancel := commandContext()
	defer cancel()
	environment.ReloadRunningBroker(ctx)
	console.Warn(
		"the %s inmate will authenticate directly inside this box; "+
			"credentials stored in this box can be read by code inside it",
		inmate.Name)
	console.Progress("using in-box login for %s in %s. Run `prison up` to apply",
		inmate.Name, project.ID)
	return nil
}

func (a *app) runInmateAuthClear(
	command *cobra.Command, inmateArg, boxArgument string,
) error {
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	console := environment.Console()
	inmateName := inmateArg
	if resolved, err := environment.Registry.Get(inmateArg); err == nil {
		inmateName = resolved.Name
	}
	project, err := environment.ResolveBoxArgument(boxArgument)
	if err != nil {
		return err
	}
	profiles, err := project.InmateAuthProfiles()
	if err != nil {
		return err
	}
	if profiles[inmateName] == "" {
		console.Progress("this project already uses the default profile for %s",
			inmateName)
		return nil
	}
	wasInBox := profiles[inmateName] == vault.InBoxInmateProfile
	if err := project.SetInmateAuthProfile(inmateName, ""); err != nil {
		return err
	}
	ctx, cancel := commandContext()
	defer cancel()
	environment.ReloadRunningBroker(ctx)
	if wasInBox {
		console.Progress(
			"using default profile for %s in %s. Run `prison up` to apply",
			inmateName, project.ID)
		return nil
	}
	console.Progress("using default profile for %s in %s",
		inmateName, project.ID)
	return nil
}

func vaultHasInmateProfile(
	opened *vault.Vault, inmate, profile string,
) (bool, error) {
	credentials, err := opened.InmateCredentials()
	if err != nil {
		return false, err
	}
	for _, credential := range credentials {
		if credential.Inmate == inmate && credential.Profile == profile {
			return true, nil
		}
	}
	return false, nil
}

func inmateProfileKey(inmate, profile string) string {
	return inmate + "/" + profile
}

func inmateProfileProjects(root *state.Root) (map[string][]string, error) {
	projects, err := root.ListProjects()
	if err != nil {
		return nil, err
	}
	byProfile := map[string][]string{}
	for _, project := range projects {
		profiles, err := project.InmateAuthProfiles()
		if err != nil {
			continue
		}
		for inmate, profile := range profiles {
			if profile == "" || profile == vault.DefaultInmateProfile ||
				profile == vault.InBoxInmateProfile {
				continue
			}
			key := inmateProfileKey(inmate, profile)
			byProfile[key] = append(byProfile[key], project.ID)
		}
	}
	return byProfile, nil
}

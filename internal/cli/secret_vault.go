package cli

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"prison/internal/broker/control"
	"prison/internal/session"
	"prison/internal/state"
	"prison/internal/ui"
	"prison/internal/vault"
)

// passphraseSource scopes `--passphrase-fd` state to one command execution so
// multiple invocations in the same process never share cached passphrases.
type passphraseSource struct {
	descriptor int
	read       bool
	value      string
}

func newPassphraseSource() *passphraseSource {
	return &passphraseSource{descriptor: -1}
}

func (p *passphraseSource) bindFlag(command *cobra.Command) {
	command.PersistentFlags().IntVar(&p.descriptor,
		"passphrase-fd", -1,
		"read the vault passphrase from this file descriptor")
}

func (p *passphraseSource) openVault(root *state.Root, console *ui.Console) (
	*vault.Vault, error) {
	opened, _, err := p.openVaultWithPassphrase(root, console)
	return opened, err
}

func (p *passphraseSource) openVaultWithPassphrase(root *state.Root, console *ui.Console) (
	*vault.Vault, string, error) {
	path := root.VaultFile()
	if !vault.Exists(path) {
		return nil, "", missingSecretVaultError(path)
	}
	passphrase, err := p.prompt(console, "vault passphrase: ")
	if err != nil {
		return nil, "", err
	}
	opened, err := vault.Open(path, passphrase)
	if err != nil {
		return nil, "", err
	}
	return opened, passphrase, nil
}

// syncBrokerVault unlocks a running broker with the passphrase the user just
// entered, or reloads an already-unlocked broker so changes apply immediately.
func syncBrokerVault(root *state.Root, passphrase string) {
	ctx, cancel := commandContext()
	defer cancel()
	client := control.NewClient(root.BrokerSocket())
	status, err := client.Status(ctx)
	if err != nil {
		return
	}
	if status.Vault != control.VaultUnlocked && passphrase != "" {
		_ = client.Unlock(ctx, passphrase)
	}
	_ = client.Reload(ctx)
}

func (p *passphraseSource) readFromDescriptor() (string, error) {
	if p.read {
		return p.value, nil
	}
	file := os.NewFile(uintptr(p.descriptor), "passphrase")
	if file == nil {
		return "", fmt.Errorf("file descriptor %d is not open", p.descriptor)
	}
	defer file.Close()
	value, err := io.ReadAll(file)
	if err != nil {
		return "", fmt.Errorf(
			"cannot read the vault passphrase from file descriptor %d: %w",
			p.descriptor, err)
	}
	p.read = true
	p.value = strings.TrimRight(string(value), "\r\n")
	return p.value, nil
}

// prompt reads `/dev/tty` when stdin is not a terminal, so piped input cannot
// supply the passphrase.
func (p *passphraseSource) prompt(console *ui.Console, prompt string) (string, error) {
	if p.descriptor >= 0 {
		return p.readFromDescriptor()
	}
	if console == nil {
		console = ui.Default()
	}
	if console.StdinIsTerminal() {
		return console.ReadSecret(prompt)
	}
	terminal, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return "", fmt.Errorf("the vault passphrase needs a terminal: %w", err)
	}
	defer terminal.Close()
	fmt.Fprint(terminal, prompt)
	typed, err := term.ReadPassword(int(terminal.Fd()))
	fmt.Fprintln(terminal)
	if err != nil {
		return "", fmt.Errorf("cannot read the passphrase: %w", err)
	}
	return string(typed), nil
}

func missingSecretVaultError(path string) error {
	return fmt.Errorf(
		"there is no vault at %s. Run `prison secret init`", path)
}

func secretNotFoundError(name string) error {
	return fmt.Errorf("no secret called %s. Run `prison secret list`", name)
}

func currentSecretProject(environment *session.Environment) (
	*state.Project, error) {
	directory, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	return environment.Root.Project(directory)
}

func secretGrantingProjects(root *state.Root) (map[string][]string, error) {
	projects, err := root.ListProjects()
	if err != nil {
		return nil, err
	}
	granting := make(map[string][]string)
	for _, project := range projects {
		granted, err := project.Grants()
		if err != nil {
			return nil, err
		}
		for _, name := range granted {
			if !slices.Contains(granting[name], project.ID) {
				granting[name] = append(granting[name], project.ID)
			}
		}
	}
	return granting, nil
}

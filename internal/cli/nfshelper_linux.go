//go:build linux

package cli

import (
	"log"

	"github.com/spf13/cobra"

	"prison/internal/isolator/firecracker"
	"prison/internal/nfsexport"
)

func (a *app) addHostPlatformCommands(group *cobra.Command) {
	group.AddCommand(a.newHostNFSHelperCommand())
}

// newHostNFSHelperCommand runs as root for the aws-firecracker isolator.
// Systemd starts one helper per user from a socket.
func (a *app) newHostNFSHelperCommand() *cobra.Command {
	var uid, gid int
	command := &cobra.Command{
		Use:    "nfs-helper",
		Short:  "export folders to boxes for one user",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			listener, err := nfsexport.ActivatedListener()
			if err != nil {
				return err
			}
			policy := nfsexport.Policy{
				UID:         uid,
				GID:         gid,
				AllowClient: firecracker.IsBoxAddress,
			}
			return nfsexport.Serve(listener, policy,
				log.New(a.consoleFor(command).ErrWriter(), "", 0))
		},
	}
	command.Flags().IntVar(&uid, "uid", -1, "the user that can export")
	command.Flags().IntVar(&gid, "gid", -1, "the group of the exports")
	_ = command.MarkFlagRequired("uid")
	_ = command.MarkFlagRequired("gid")
	return command
}

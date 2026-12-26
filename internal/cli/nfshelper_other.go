//go:build !linux

package cli

import "github.com/spf13/cobra"

func (a *app) addHostPlatformCommands(*cobra.Command) {}

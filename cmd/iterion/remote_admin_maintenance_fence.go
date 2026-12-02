package main

import (
	"github.com/SocialGouv/iterion/pkg/cli"
	"github.com/spf13/cobra"
)

func newRemoteAdminMaintenanceFenceCmd() *cobra.Command {
	var reason string
	cmd := &cobra.Command{Use: "fence --reason TEXT", Short: "Arm the fence: refuse every new launch until it is lifted", Args: cobra.NoArgs, RunE: remoteRunE(func(cmd *cobra.Command, _ []string, c *cli.RemoteClient, p *cli.Printer) error {
		return setMaintenanceFence(cmd.Context(), c, p, true, reason)
	})}
	cmd.Flags().StringVar(&reason, "reason", "", "Why launches are paused; recorded, audited and shown to every studio user")
	mustMarkRequired(cmd, "reason")
	return cmd
}

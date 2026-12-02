package main

import (
	"github.com/SocialGouv/iterion/pkg/cli"
	"github.com/spf13/cobra"
)

func newRemoteAdminMaintenanceLiftCmd() *cobra.Command {
	var reason string
	cmd := &cobra.Command{Use: "lift --reason TEXT", Short: "Lift the fence: admit new launches again", Args: cobra.NoArgs, RunE: remoteRunE(func(cmd *cobra.Command, _ []string, c *cli.RemoteClient, p *cli.Printer) error {
		return setMaintenanceFence(cmd.Context(), c, p, false, reason)
	})}
	cmd.Flags().StringVar(&reason, "reason", "", "Why launches are admitted again; recorded and audited")
	mustMarkRequired(cmd, "reason")
	return cmd
}

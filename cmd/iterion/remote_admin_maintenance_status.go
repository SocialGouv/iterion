package main

import (
	"github.com/SocialGouv/iterion/pkg/cli"
	"github.com/SocialGouv/iterion/pkg/platformcfg"
	"github.com/spf13/cobra"
)

func newRemoteAdminMaintenanceStatusCmd() *cobra.Command {
	return &cobra.Command{Use: "status", Short: "Show whether the fence is armed, since when, why and by whom", Args: cobra.NoArgs, RunE: remoteRunE(func(cmd *cobra.Command, _ []string, c *cli.RemoteClient, p *cli.Printer) error {
		var rec platformcfg.Maintenance
		raw, err := c.Call(cmd.Context(), "GET", maintenancePath, nil, &rec)
		if err != nil {
			return err
		}
		printMaintenance(p, raw, rec)
		return nil
	})}
}

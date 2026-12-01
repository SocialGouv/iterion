package main

import (
	"github.com/SocialGouv/iterion/pkg/cli"
	"github.com/spf13/cobra"
)

var remoteBotsSetupCmd = &cobra.Command{
	Use:   "setup [name]",
	Short: "Show what connecting a bot in the team still needs (without a name: every bot's setup chip)",
	Args:  cobra.MaximumNArgs(1),
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		name := ""
		if len(args) == 1 {
			name = args[0]
		}
		return cli.RemoteBotsSetup(cmd.Context(), c, p, remoteTeamFlag, name)
	}),
}

func init() {
	remoteBotsSetupCmd.Flags().StringVar(&remoteTeamFlag, "team", "", "Team id (default: switched/active team)")
	remoteBotsCmd.AddCommand(remoteBotsSetupCmd)
}

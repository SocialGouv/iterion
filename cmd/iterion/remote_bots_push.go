package main

import (
	"github.com/SocialGouv/iterion/pkg/cli"
	"github.com/spf13/cobra"
)

var remoteBotsPushOpts cli.RemoteBotsPushOptions

var remoteBotsPushCmd = &cobra.Command{
	Use:   "push <dir|file.botz>",
	Short: "Push a bot bundle (directory or .botz) to the team bot store",
	Long: "Push a bot bundle to the team bot store, through the same write the studio editor uses: the server compiles it before it lands.\n\n" +
		"The slug defaults to the manifest name, else the directory or file name. An existing team bot is replaced only with --replace.",
	Args: cobra.ExactArgs(1),
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		opts := remoteBotsPushOpts
		opts.Team = remoteTeamFlag
		return cli.RemoteBotsPush(cmd.Context(), c, p, args[0], opts)
	}),
}

func init() {
	remoteBotsPushCmd.Flags().StringVar(&remoteTeamFlag, "team", "", "Team id (default: switched/active team)")
	remoteBotsPushCmd.Flags().StringVar(&remoteBotsPushOpts.Slug, "slug", "", "Team bot slug (default: the manifest name, else the directory or file name)")
	remoteBotsPushCmd.Flags().BoolVar(&remoteBotsPushOpts.Replace, "replace", false, "Overwrite an existing team bot of that slug")
	remoteBotsPushCmd.Flags().BoolVar(&remoteBotsPushOpts.AllowFold, "allow-fold", false, "Push even when the bundle folds a stored multi-line value onto one line (#1612); each fold comes back as a warning")
	remoteBotsCmd.AddCommand(remoteBotsPushCmd)
}

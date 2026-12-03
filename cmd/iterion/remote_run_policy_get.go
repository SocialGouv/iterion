package main

import (
	"github.com/SocialGouv/iterion/pkg/cli"
	"github.com/spf13/cobra"
)

func newRemoteRunPolicyGetCmd() *cobra.Command {
	var scope runPolicyScopeFlags
	cmd := &cobra.Command{
		Use:   "get (--platform | --org ID | --team ID [--bot NAME])",
		Short: "Print a level's stored run policy and what it resolves to, with the level each field comes from",
		Args:  cobra.NoArgs,
		RunE: remoteRunE(func(cmd *cobra.Command, _ []string, c *cli.RemoteClient, p *cli.Printer) error {
			path, err := scope.path()
			if err != nil {
				return err
			}
			return cli.RemoteGetPrint(cmd.Context(), c, p, path)
		}),
	}
	scope.bind(cmd)
	return cmd
}

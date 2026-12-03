package main

import (
	"github.com/SocialGouv/iterion/pkg/cli"
	"github.com/SocialGouv/iterion/pkg/runpolicy"
	"github.com/spf13/cobra"
)

func newRemoteRunPolicyClearCmd() *cobra.Command {
	var scope runPolicyScopeFlags
	cmd := &cobra.Command{
		Use:   "clear (--platform | --org ID | --team ID [--bot NAME])",
		Short: "Clear a level's run policy: it inherits every field from the level above again",
		Args:  cobra.NoArgs,
		RunE: remoteRunE(func(cmd *cobra.Command, _ []string, c *cli.RemoteClient, p *cli.Printer) error {
			path, err := scope.path()
			if err != nil {
				return err
			}
			return editRunPolicyLevel(cmd, c, p, path, func(*runpolicy.Policy) (*runpolicy.Policy, error) { return nil, nil })
		}),
	}
	scope.bind(cmd)
	return cmd
}

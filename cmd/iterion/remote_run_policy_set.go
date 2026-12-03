package main

import (
	"github.com/SocialGouv/iterion/pkg/cli"
	"github.com/SocialGouv/iterion/pkg/runpolicy"
	"github.com/spf13/cobra"
)

func newRemoteRunPolicySetCmd() *cobra.Command {
	var (
		scope runPolicyScopeFlags
		warm  string
	)
	cmd := &cobra.Command{
		Use:   "set (--platform | --org ID | --team ID [--bot NAME]) --human-pause-warm DURATION",
		Short: "Set a level's warm window for human-gate pauses; the level's other fields are kept",
		Long: `Set how long a run paused at a human gate keeps its runner and sandbox
before it is parked (ADR-183): a Go duration ("15m", "90s"); "0s" parks at
once. The nearest level that sets it wins at launch; a run keeps the window
it launched with.`,
		Args: cobra.NoArgs,
		RunE: remoteRunE(func(cmd *cobra.Command, _ []string, c *cli.RemoteClient, p *cli.Printer) error {
			path, err := scope.path()
			if err != nil {
				return err
			}
			return editRunPolicyLevel(cmd, c, p, path, func(stored *runpolicy.Policy) (*runpolicy.Policy, error) {
				next := runpolicy.Policy{}
				if stored != nil {
					next = *stored
				}
				next.HumanPauseWarm = &warm
				// The server's refusal, named by the flag the operator typed.
				if err := next.Validate(); err != nil {
					return nil, err
				}
				return &next, nil
			})
		}),
	}
	scope.bind(cmd)
	cmd.Flags().StringVar(&warm, "human-pause-warm", "", `How long a human-gate pause stays warm ("15m"; "0s" parks at once)`)
	mustMarkRequired(cmd, "human-pause-warm")
	return cmd
}

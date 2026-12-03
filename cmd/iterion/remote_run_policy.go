package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/SocialGouv/iterion/pkg/cli"
	"github.com/SocialGouv/iterion/pkg/runpolicy"
	"github.com/spf13/cobra"
)

// remote run-policy — how a run behaves while it executes (ADR-183), one
// document per level of the configuration cascade: the platform
// (super-admin), an org (org admin), a team (team admin) and a bot in its
// team (team admin). The nearest level that sets a field wins at launch.

// runPolicyScopeFlags names the one level a command reads or writes.
type runPolicyScopeFlags struct {
	platform bool
	org      string
	team     string
	bot      string
}

func (f *runPolicyScopeFlags) bind(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&f.platform, "platform", false, "The platform level (super-admin)")
	cmd.Flags().StringVar(&f.org, "org", "", "An org's level, by org ID (org admin)")
	cmd.Flags().StringVar(&f.team, "team", "", "A team's level, by team ID (team admin); with --bot, that bot's level in the team")
	cmd.Flags().StringVar(&f.bot, "bot", "", "A bot's level in --team (team admin)")
}

// path is the level's run-policy route, or why the flags name no single level.
func (f *runPolicyScopeFlags) path() (string, error) {
	set := 0
	for _, on := range []bool{f.platform, f.org != "", f.team != ""} {
		if on {
			set++
		}
	}
	switch {
	case set != 1:
		return "", errors.New("name exactly one level: --platform, --org ID, or --team ID (with --bot NAME for a bot in that team)")
	case f.bot != "" && f.team == "":
		return "", errors.New("--bot names a bot in a team: pass --team ID with it")
	case f.platform:
		return "/api/admin/run-policy", nil
	case f.org != "":
		return "/api/orgs/" + url.PathEscape(f.org) + "/run-policy", nil
	case f.bot != "":
		return "/api/teams/" + url.PathEscape(f.team) + "/bots/" + url.PathEscape(f.bot) + "/run-policy", nil
	default:
		return "/api/teams/" + url.PathEscape(f.team) + "/run-policy", nil
	}
}

// runPolicyLevel is the part of a level's view an edit reads: its stored
// policy and the updated_at its write is conditional on.
type runPolicyLevel struct {
	Policy    *runpolicy.Policy `json:"policy"`
	UpdatedAt *time.Time        `json:"updated_at,omitempty"`
}

func readRunPolicyLevel(cmd *cobra.Command, c *cli.RemoteClient, path string) (runPolicyLevel, error) {
	var level runPolicyLevel
	raw, err := c.Call(cmd.Context(), "GET", path, nil, nil)
	if err != nil {
		return level, err
	}
	if err := json.Unmarshal(raw, &level); err != nil {
		return level, fmt.Errorf("decode the run policy at %s: %w", path, err)
	}
	return level, nil
}

// editRunPolicyLevel applies one edit to a level's stored policy and writes
// it back under the updated_at its read carried. A 409 means another admin
// wrote in between: the edit is re-read and re-applied once, then the
// operator hears about it. apply returns nil to clear the level.
func editRunPolicyLevel(cmd *cobra.Command, c *cli.RemoteClient, p *cli.Printer, path string, apply func(*runpolicy.Policy) (*runpolicy.Policy, error)) error {
	for attempt := 0; ; attempt++ {
		level, err := readRunPolicyLevel(cmd, c, path)
		if err != nil {
			return err
		}
		next, err := apply(level.Policy)
		if err != nil {
			return err
		}
		resp, err := c.Call(cmd.Context(), "PUT", path, struct {
			Policy            *runpolicy.Policy `json:"policy"`
			ExpectedUpdatedAt *time.Time        `json:"expected_updated_at,omitempty"`
		}{next, level.UpdatedAt}, nil)
		var apiErr *cli.APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict && attempt == 0 {
			continue
		}
		if err != nil {
			return err
		}
		cli.PrintRemoteJSON(p, resp)
		return nil
	}
}

func newRemoteRunPolicyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run-policy",
		Short: "Read or set a run policy level: how long a human-gate pause stays warm (ADR-183)",
	}
	cmd.AddCommand(newRemoteRunPolicyGetCmd(), newRemoteRunPolicySetCmd(), newRemoteRunPolicyClearCmd())
	return cmd
}

func init() { remoteCmd.AddCommand(newRemoteRunPolicyCmd()) }

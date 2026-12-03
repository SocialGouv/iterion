package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"unicode/utf8"

	"github.com/SocialGouv/iterion/pkg/cli"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// remote teams / orgs / me — identity and tenancy management.

var remoteTeamFlag string
var remoteOrgFlag string

// resolveRemoteTeam applies the flag > env/persisted > active-team chain.
func resolveRemoteTeam(cmd *cobra.Command, c *cli.RemoteClient) (string, error) {
	return c.ResolveTeam(cmd.Context(), remoteTeamFlag)
}

func resolveRemoteOrg(cmd *cobra.Command, c *cli.RemoteClient) (string, error) {
	return c.ResolveOrg(cmd.Context(), remoteOrgFlag)
}

// scopeWord names the tenancy scope in Short strings ("team"/"org").
func scopeWord(prefix string) string {
	if prefix == "/api/orgs" {
		return "org"
	}
	return "team"
}

// memberPath appends a user id to a members collection URL.
//
// PathEscape is load-bearing: an id is operator input reaching a URL PATH,
// and Go's ServeMux cleans dot-segments and answers 307, which the client
// follows preserving method AND body. Concatenated raw, `../../t-other/
// members/u-9` silently retargets the write to another tenant and the CLI
// reports success. The server re-authorises against the post-redirect path,
// so nothing is granted that the caller did not already hold — but a write
// landing somewhere the operator did not name, under exit 0, is its own
// defect.
func memberPath(base, userID string) string {
	return base + "/" + url.PathEscape(userID)
}

// jsonBody encodes a flat string body with a real JSON encoder.
//
// fmt.Sprintf("%q") emits GO string syntax, which is not JSON: `\a`, `\v` and
// `\xNN` are valid Go and invalid JSON, so an argument carrying a control
// byte produced a malformed body and the operator read the server's decode
// failure instead of "invalid role" / "invalid status". No injection was ever
// possible — quote and backslash are escaped correctly by both — the point is
// the diagnostic.
//
// The UTF-8 check is NOT decoration. json.Marshal does not fail on invalid
// UTF-8: it substitutes U+FFFD, so `remote labels rename <from> <to>` with a
// stray byte in argv would send a DIFFERENT string than the operator typed
// and exit 0. Trading an explicit error for a silent substitution is the one
// way this helper could be worse than the `%q` it replaced.
//
// One helper rather than a `%q` template per command: the hand-built form was
// copied to seven call sites across four files, and the eighth would have
// been copied too.
func jsonBody(fields map[string]string) ([]byte, error) {
	for k, v := range fields {
		if !utf8.ValidString(v) {
			return nil, fmt.Errorf("%s is not valid UTF-8 — it would be silently rewritten on the way out", k)
		}
	}
	b, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("encode request body: %w", err)
	}
	return b, nil
}

func roleBody(role string) ([]byte, error) { return jsonBody(map[string]string{"role": role}) }

// rolesHint names the role vocabulary of a tenancy scope, for help text.
// The server is the authority; this only spares a round trip to find out.
func rolesHint(prefix string) string {
	if prefix == "/api/orgs" {
		return "member|admin|owner"
	}
	return "viewer|member|admin|owner|config_editor"
}

// membersCmd builds the members command for a tenancy scope; prefix is
// "/api/teams" or "/api/orgs" and resolve yields the scoped id.
//
// `add` lives here rather than next to one scope so both gain it at once:
// the org half was missing for as long as this helper carried only
// set-role and remove, which left the PREREQUISITE of a team grant — an
// org membership — reachable only through the `remote api` escape hatch.
func membersCmd(resolve func(*cobra.Command, *cli.RemoteClient) (string, error), prefix string) *cobra.Command {
	usage := "usage: members [add <user-id> <role>|set-role <user-id> <role>|remove <user-id>]"
	return &cobra.Command{
		Use:   "members [add <user-id> <role>|set-role <user-id> <role>|remove <user-id>]",
		Short: "List or manage " + scopeWord(prefix) + " members",
		Long: "Roles: " + rolesHint(prefix) + ".\n\n" +
			"`add` places an account that ALREADY EXISTS, idempotently — the direct\n" +
			"counterpart of an email invitation, for the case the invitation cannot\n" +
			"serve. `set-role` updates an EXISTING membership and fails when there is\n" +
			"none; `add` creates or updates.\n\n" +
			"A team grant requires the user to already be a member of the team's org,\n" +
			"so for someone new to the org the order is: `orgs members add`, then\n" +
			"`teams members add`.\n\n" +
			"`orgs members add` is SUPER-ADMIN only: naming an account id is not the\n" +
			"same right as naming an address its owner answers at. An org admin adds\n" +
			"someone with `orgs invitations` and keeps `set-role`/`remove` over the\n" +
			"members they already hold. `teams members add` stays open to them — its\n" +
			"candidates are already in the org.",
		Args: cobra.MaximumNArgs(3),
		RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
			id, err := resolve(cmd, c)
			if err != nil {
				return err
			}
			base := prefix + "/" + id + "/members"
			switch {
			case len(args) == 0:
				return cli.RemoteGetPrint(cmd.Context(), c, p, base)
			case args[0] == "add" && len(args) == 3:
				body, err := roleBody(args[2])
				if err != nil {
					return err
				}
				return cli.RemoteSendPrint(cmd.Context(), c, p, "PUT", memberPath(base, args[1]), body)
			case args[0] == "set-role" && len(args) == 3:
				body, err := roleBody(args[2])
				if err != nil {
					return err
				}
				return cli.RemoteSendPrint(cmd.Context(), c, p, "PATCH", memberPath(base, args[1]), body)
			case args[0] == "remove" && len(args) == 2:
				return cli.RemoteSendPrint(cmd.Context(), c, p, "DELETE", memberPath(base, args[1]), nil)
			default:
				return fmt.Errorf("%s", usage)
			}
		}),
	}
}

// invitationsCmd builds the invitations command for a tenancy scope;
// same prefix/resolve contract as membersCmd.
func invitationsCmd(resolve func(*cobra.Command, *cli.RemoteClient) (string, error), prefix string) *cobra.Command {
	return &cobra.Command{
		Use:   "invitations [create <email>|delete <invite-id>]",
		Short: "List or manage " + scopeWord(prefix) + " invitations",
		Long: `List, create or delete ` + scopeWord(prefix) + ` invitations.

` + "`create <email>`" + ` invites an address at the team role --role (default
member). From the personal access token the CLI stores, the instance emails
the invitation to that address and answers "delivery": "email" with no token:
the token reaches the mailbox alone, and the invitation lives no longer than
the stored token: it expires no later, and revoking that token ends it —
` + "`teams switch`" + ` revokes the token it replaces and lists the invitations
that ended with it, to send again. An instance with no mailer refuses it —
invite from the studio then. From a session token the response carries the token to hand
over ("delivery": "link").

Accepting makes the invitee a member of the team's organization. A team
invitation never makes an org admin; an org invitation names the org role
with --org-role (member, admin or owner — default member), capped at your
own.`,
		Args: cobra.MaximumNArgs(2),
		RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
			id, err := resolve(cmd, c)
			if err != nil {
				return err
			}
			base := prefix + "/" + id + "/invitations"
			switch {
			case len(args) == 0:
				return cli.RemoteGetPrint(cmd.Context(), c, p, base)
			case args[0] == "create" && len(args) == 2:
				// A stored personal access token mints an invitation the
				// instance emails, never hands back (MintEmailedInvitation).
				role := remoteInviteRole
				if role == "" {
					role = "member"
				}
				req := map[string]string{"email": args[1], "role": role}
				if remoteInviteOrgRole != "" {
					req["org_role"] = remoteInviteOrgRole
				}
				if remoteInviteTeam != "" {
					req["team_id"] = remoteInviteTeam
				}
				body, err := json.Marshal(req)
				if err != nil {
					return fmt.Errorf("encode invitation: %w", err)
				}
				return cli.RemoteSendPrint(cmd.Context(), c, p, "POST", base, body)
			case args[0] == "delete" && len(args) == 2:
				return cli.RemoteSendPrint(cmd.Context(), c, p, "DELETE", base+"/"+url.PathEscape(args[1]), nil)
			default:
				return fmt.Errorf("usage: invitations [create <email>|delete <invite-id>]")
			}
		}),
	}
}

var remoteTeamsCmd = &cobra.Command{
	Use:   "teams",
	Short: "Teams on the remote instance",
}

var remoteTeamsListCmd = &cobra.Command{
	Use:   "list",
	Short: "List your teams",
	Args:  cobra.NoArgs,
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		return cli.RemoteTeamsList(cmd.Context(), c, p)
	}),
}

var remoteTeamsCreateOrg string

var remoteTeamsCreateCmd = &cobra.Command{
	Use:   "create <name>",
	Short: "Create a team",
	Args:  cobra.ExactArgs(1),
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		body := map[string]string{"name": args[0]}
		if remoteTeamsCreateOrg != "" {
			body["org_id"] = remoteTeamsCreateOrg
		}
		raw, err := c.Call(cmd.Context(), "POST", "/api/teams", body, nil)
		if err != nil {
			return err
		}
		cli.PrintRemoteJSON(p, raw)
		return nil
	}),
}

var remoteTeamsSwitchCmd = &cobra.Command{
	Use:   "switch <team-id>",
	Short: "Switch the CLI's default team (mints a team-pinned token via a browser approval)",
	Long: "Switch the CLI's default team.\n\n" +
		"A token's team is fixed when it is minted, so switching means minting a\n" +
		"new one pinned to the target team — and a stored token may not mint one\n" +
		"(the instance refuses it), so the switch re-opens the browser approval\n" +
		"(the studio's /cli-auth page) with the team pinned: the approving session\n" +
		"mints the token, the CLI stores it, and the previous CLI token is revoked.\n" +
		"Headless: `iterion remote login <url> --email <you> --team <id>`.",
	Args: cobra.ExactArgs(1),
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		return cli.RemoteTeamsSwitch(cmd.Context(), c, p, args[0], cliTokenName(), cliTeamApproval(c))
	}),
}

var remoteTeamsMembersCmd = membersCmd(resolveRemoteTeam, "/api/teams")

var remoteInviteRole string

// remoteInviteOrgRole is `orgs invitations create --org-role`: the org
// membership the invitation writes, apart from its team role.
var remoteInviteOrgRole string

// remoteInviteTeam is `orgs invitations create --team`: the team of the org
// the invitation joins (default: the org's primary team).
var remoteInviteTeam string

var remoteTeamsInvitationsCmd = invitationsCmd(resolveRemoteTeam, "/api/teams")

// --- orgs ---

var remoteOrgsCmd = &cobra.Command{
	Use:   "orgs",
	Short: "Organizations on the remote instance",
}

var remoteOrgsListCmd = &cobra.Command{
	Use:   "list",
	Short: "List your orgs",
	Args:  cobra.NoArgs,
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		return cli.RemoteOrgsList(cmd.Context(), c, p)
	}),
}

var remoteOrgsSwitchCmd = &cobra.Command{
	Use:   "switch <org-id>",
	Short: "Set the CLI's default org",
	Args:  cobra.ExactArgs(1),
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		return cli.RemoteOrgsSwitch(cmd.Context(), c, p, args[0])
	}),
}

var remoteOrgsMembersCmd = membersCmd(resolveRemoteOrg, "/api/orgs")

var remoteOrgsInvitationsCmd = invitationsCmd(resolveRemoteOrg, "/api/orgs")

var remoteOrgsUsageCmd = &cobra.Command{
	Use:   "usage",
	Short: "Org monthly usage (runs, cost, quotas)",
	Args:  cobra.NoArgs,
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		org, err := resolveRemoteOrg(cmd, c)
		if err != nil {
			return err
		}
		return cli.RemoteGetPrint(cmd.Context(), c, p, "/api/orgs/"+org+"/usage")
	}),
}

var remoteOrgsTeamsCmd = &cobra.Command{
	Use:   "teams [create <name>]",
	Short: "List or create teams inside the org",
	Args:  cobra.MaximumNArgs(2),
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		org, err := resolveRemoteOrg(cmd, c)
		if err != nil {
			return err
		}
		base := "/api/orgs/" + org + "/teams"
		switch {
		case len(args) == 0:
			return cli.RemoteGetPrint(cmd.Context(), c, p, base)
		case args[0] == "create" && len(args) == 2:
			body, err := jsonBody(map[string]string{"name": args[1]})
			if err != nil {
				return err
			}
			return cli.RemoteSendPrint(cmd.Context(), c, p, "POST", base, body)
		default:
			return fmt.Errorf("usage: teams [create <name>]")
		}
	}),
}

// --- me ---

var remoteMeCmd = &cobra.Command{
	Use:   "me",
	Short: "Your account on the remote instance",
}

var remoteMePasswordCmd = &cobra.Command{
	Use:   "password",
	Short: "Change your password (prompts; never takes passwords as args)",
	Long: "Change your password. The stored token cannot change its own account's\n" +
		"credentials, so the command signs in with the current password and changes\n" +
		"it under that session, as the studio does. Every other session is signed\n" +
		"out; personal access tokens, this CLI's included, keep working.",
	Args: cobra.NoArgs,
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			return fmt.Errorf("password change needs an interactive terminal")
		}
		fmt.Fprint(os.Stderr, "Current password: ")
		oldPw, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return err
		}
		fmt.Fprint(os.Stderr, "New password: ")
		newPw, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return err
		}
		if err := c.ChangePassword(cmd.Context(), string(oldPw), string(newPw)); err != nil {
			return err
		}
		p.Line("Password changed: every other session is signed out, personal access tokens keep working")
		return nil
	}),
}

var remoteMeSessionsRevokeCmd = &cobra.Command{
	Use:   "sessions-revoke-all",
	Short: "Sign out everywhere: end every session, revoke every personal access token (this CLI's included) and disconnect the SSO identities a session connected",
	Args:  cobra.NoArgs,
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		return cli.RemoteSendPrint(cmd.Context(), c, p, "POST", "/api/me/sessions/revoke-all", nil)
	}),
}

var remoteMeSSOLinksCmd = &cobra.Command{
	Use:   "sso-links",
	Short: "List your linked SSO identities",
	Args:  cobra.NoArgs,
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		return cli.RemoteGetPrint(cmd.Context(), c, p, "/api/me/sso/links")
	}),
}

func init() {
	remoteTeamsCreateCmd.Flags().StringVar(&remoteTeamsCreateOrg, "org", "", "Org to create the team in")
	remoteTeamsMembersCmd.Flags().StringVar(&remoteTeamFlag, "team", "", "Team id (default: switched/active team)")
	remoteTeamsInvitationsCmd.Flags().StringVar(&remoteTeamFlag, "team", "", "Team id (default: switched/active team)")
	remoteTeamsInvitationsCmd.Flags().StringVar(&remoteInviteRole, "role", "", "Invitation team role (default member); the invitee joins the org as a member")
	remoteTeamsCmd.AddCommand(remoteTeamsListCmd, remoteTeamsCreateCmd, remoteTeamsSwitchCmd, remoteTeamsMembersCmd, remoteTeamsInvitationsCmd)

	for _, c := range []*cobra.Command{remoteOrgsMembersCmd, remoteOrgsInvitationsCmd, remoteOrgsUsageCmd, remoteOrgsTeamsCmd} {
		c.Flags().StringVar(&remoteOrgFlag, "org", "", "Org id (default: switched/active org)")
	}
	remoteOrgsInvitationsCmd.Flags().StringVar(&remoteInviteRole, "role", "", "Invitation team role (default member)")
	remoteOrgsInvitationsCmd.Flags().StringVar(&remoteInviteOrgRole, "org-role", "", "Org role the invitation writes: member, admin or owner (default member)")
	remoteOrgsInvitationsCmd.Flags().StringVar(&remoteInviteTeam, "team", "", "Team of the org the invitation joins (default: the org's primary team; a token pinned to a team invites into that team only)")
	remoteOrgsCmd.AddCommand(remoteOrgsListCmd, remoteOrgsSwitchCmd, remoteOrgsMembersCmd, remoteOrgsInvitationsCmd, remoteOrgsUsageCmd, remoteOrgsTeamsCmd)

	remoteMeCmd.AddCommand(remoteMePasswordCmd, remoteMeSessionsRevokeCmd, remoteMeSSOLinksCmd)

	remoteCmd.AddCommand(remoteTeamsCmd, remoteOrgsCmd, remoteMeCmd)
}

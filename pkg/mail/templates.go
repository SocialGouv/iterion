package mail

import (
	"fmt"
	"html/template"
	"strings"
)

// ResetData parameterises the password-reset email.
type ResetData struct {
	// ResetURL is the SPA link carrying the one-shot token, e.g.
	// https://iterion.example.org/auth/reset?token=iar_…
	ResetURL string
	// ExpiresMinutes is the token lifetime for the copy.
	ExpiresMinutes int
}

// InviteData parameterises the invitation email.
type InviteData struct {
	TeamName string
	Role     string
	// OrgName and OrgRole are the team's parent org and the org membership
	// accepting writes there. The message names them only for a role above
	// member — the one an invitee must know they are being handed.
	OrgName string
	OrgRole string
	// AcceptURL is the SPA link carrying the invitation token.
	AcceptURL string
	// InvitedBy is a display hint (email of the inviting admin).
	InvitedBy string
}

// RenderPasswordReset builds the password-reset message for `to`.
func RenderPasswordReset(to string, d ResetData) Message {
	text := fmt.Sprintf(`Someone (hopefully you) requested a password reset for this iterion account.

Reset your password: %s

The link expires in %d minutes and can be used once. If you didn't
request this, ignore this email — your password is unchanged.`, d.ResetURL, d.ExpiresMinutes)
	html := fmt.Sprintf(`<p>Someone (hopefully you) requested a password reset for this iterion account.</p>
<p><a href="%s">Reset your password</a></p>
<p>The link expires in %d minutes and can be used once. If you didn't request this, ignore this email — your password is unchanged.</p>`,
		template.HTMLEscapeString(d.ResetURL), d.ExpiresMinutes)
	return Message{To: to, Subject: "Reset your iterion password", TextBody: text, HTMLBody: html}
}

// RenderInvitation builds the team-invitation message for `to`.
func RenderInvitation(to string, d InviteData) Message {
	by := ""
	if d.InvitedBy != "" {
		by = fmt.Sprintf(" by %s", d.InvitedBy)
	}
	orgText, orgHTML := "", ""
	if d.OrgRole == "admin" || d.OrgRole == "owner" {
		org := strings.TrimSpace(d.OrgName)
		if org == "" {
			org = "its organization"
		} else {
			org = fmt.Sprintf("its organization %q", org)
		}
		orgText = fmt.Sprintf("\n\nAccepting also makes you %s of %s: every team in it, its members and its sign-in.", d.OrgRole, org)
		orgHTML = fmt.Sprintf("<p>Accepting also makes you <b>%s</b> of %s: every team in it, its members and its sign-in.</p>\n",
			template.HTMLEscapeString(d.OrgRole), template.HTMLEscapeString(org))
	}
	text := fmt.Sprintf(`You've been invited%s to join the iterion team %q as %s.%s

Accept the invitation: %s

If you don't have an account yet, the link lets you register with
this email address.`, by, d.TeamName, d.Role, orgText, d.AcceptURL)
	html := fmt.Sprintf(`<p>You've been invited%s to join the iterion team <b>%s</b> as <b>%s</b>.</p>
%s<p><a href="%s">Accept the invitation</a></p>
<p>If you don't have an account yet, the link lets you register with this email address.</p>`,
		template.HTMLEscapeString(by), template.HTMLEscapeString(d.TeamName),
		template.HTMLEscapeString(d.Role), orgHTML, template.HTMLEscapeString(d.AcceptURL))
	return Message{To: to, Subject: fmt.Sprintf("Invitation to join %s on iterion", strings.TrimSpace(d.TeamName)), TextBody: text, HTMLBody: html}
}

// EmailChangeData parameterises the message that confirms a new account
// address, sent to that address.
type EmailChangeData struct {
	// ConfirmURL is the SPA link carrying the one-shot token, e.g.
	// https://iterion.example.org/auth/email/confirm?token=iae_…
	ConfirmURL string
	// ExpiresMinutes is the token lifetime for the copy.
	ExpiresMinutes int
}

// RenderEmailChangeConfirm builds the message asking the owner of `to` to
// confirm it as the address of their iterion account.
func RenderEmailChangeConfirm(to string, d EmailChangeData) Message {
	text := fmt.Sprintf(`Someone (hopefully you) asked to use this address for an iterion account.

Confirm this address: %s

The link expires in %d minutes and can be used once. Until it is
confirmed, the account keeps its current address. If you didn't ask
for this, ignore this email.`, d.ConfirmURL, d.ExpiresMinutes)
	html := fmt.Sprintf(`<p>Someone (hopefully you) asked to use this address for an iterion account.</p>
<p><a href="%s">Confirm this address</a></p>
<p>The link expires in %d minutes and can be used once. Until it is confirmed, the account keeps its current address. If you didn't ask for this, ignore this email.</p>`,
		template.HTMLEscapeString(d.ConfirmURL), d.ExpiresMinutes)
	return Message{To: to, Subject: "Confirm your new iterion email address", TextBody: text, HTMLBody: html}
}

// EmailChangedData parameterises the notice of an address change.
type EmailChangedData struct {
	// From and To are the account's previous and new addresses.
	From, To string
	// ByAdmin is true when a platform administrator made the change.
	ByAdmin bool
}

// RenderEmailChanged builds the notice sent to `to` — the previous address
// or, for a change an administrator made, the new one too — that the
// account's address moved from d.From to d.To.
func RenderEmailChanged(to string, d EmailChangedData) Message {
	who := "The address of your iterion account was changed"
	if d.ByAdmin {
		who = "A platform administrator changed the address of your iterion account"
	}
	text := fmt.Sprintf(`%s from %s to %s.

You now sign in with %s. If you didn't expect this change, contact your
iterion administrator.`, who, d.From, d.To, d.To)
	html := fmt.Sprintf(`<p>%s from <b>%s</b> to <b>%s</b>.</p>
<p>You now sign in with <b>%s</b>. If you didn't expect this change, contact your iterion administrator.</p>`,
		template.HTMLEscapeString(who), template.HTMLEscapeString(d.From), template.HTMLEscapeString(d.To), template.HTMLEscapeString(d.To))
	return Message{To: to, Subject: "Your iterion email address was changed", TextBody: text, HTMLBody: html}
}

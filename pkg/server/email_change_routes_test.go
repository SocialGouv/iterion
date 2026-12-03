package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/audit"
	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/mail"
)

// emailChangeFixture is the derivation fixture with a mailer, the
// email-change store and an audit log wired: what POST /api/me/email, POST
// /api/auth/email/confirm and the admin edit act on.
type emailChangeFixture struct {
	*derivationFixture
	mailer *recordingMailer
	audit  *audit.MemoryStore
}

func newEmailChangeFixture(t *testing.T, mailer mail.Mailer) *emailChangeFixture {
	t.Helper()
	rec, _ := mailer.(*recordingMailer)
	f := &emailChangeFixture{mailer: rec, audit: audit.NewMemoryStore()}
	f.derivationFixture = newDerivationFixtureWithAuth(t, func(c *auth.Config) {
		c.Mailer = mailer
		c.EmailChanges = auth.NewMemoryEmailChangeStore()
		c.PublicURL = "https://iterion.example"
	}, func(c *Config) { c.Audit = f.audit })
	return f
}

// sentTo answers the messages recorded for addr.
func (f *emailChangeFixture) sentTo(addr string) []mail.Message {
	var out []mail.Message
	for _, m := range f.mailer.messages() {
		if m.To == addr {
			out = append(out, m)
		}
	}
	return out
}

// linkToken pulls the email-change token out of the last message sent to addr.
func (f *emailChangeFixture) linkToken(t *testing.T, addr string) string {
	t.Helper()
	msgs := f.sentTo(addr)
	if len(msgs) == 0 {
		t.Fatalf("no message sent to %s", addr)
	}
	body := msgs[len(msgs)-1].TextBody
	i := strings.Index(body, auth.EmailChangeTokenPrefix)
	if i < 0 {
		t.Fatalf("no email change token in %q", body)
	}
	tok := body[i:]
	if j := strings.IndexAny(tok, " \n\r"); j > 0 {
		tok = tok[:j]
	}
	return tok
}

func (f *emailChangeFixture) meEmail(t *testing.T, bearer string) string {
	t.Helper()
	code, _, body := f.call(t, http.MethodGet, "/api/auth/me", bearer, "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/auth/me: %d %s", code, body)
	}
	var me AuthMeResponse
	if err := json.Unmarshal([]byte(body), &me); err != nil {
		t.Fatal(err)
	}
	return me.User.Email
}

// TestTheOwnerChangesTheAccountEmail walks the self-service change end to
// end: the request proven by the password, the link sent to the new address
// only, its redemption without a session, the identity read back, the audit
// line and the notice to the address left.
func TestTheOwnerChangesTheAccountEmail(t *testing.T) {
	f := newEmailChangeFixture(t, &recordingMailer{})
	code, _, body := f.call(t, http.MethodPost, "/api/me/email", f.user.AccessToken,
		`{"new_email":"Moved@Example.com","current_password":"`+fixturePassword+`"}`)
	if code != http.StatusAccepted || !strings.Contains(body, `"pending_email":"moved@example.com"`) {
		t.Fatalf("request: %d %s, want 202 naming the pending address", code, body)
	}
	if len(f.sentTo(fixtureEmail)) != 0 {
		t.Fatal("the request mailed the current address")
	}
	if got := f.meEmail(t, f.user.AccessToken); got != fixtureEmail {
		t.Fatalf("the request moved the account before its confirmation: %s", got)
	}
	tok := f.linkToken(t, "moved@example.com")

	if code, _, body := f.call(t, http.MethodPost, "/api/auth/email/confirm", "", `{"token":"iae_not-the-link"}`); code != http.StatusBadRequest || !strings.Contains(body, "email_change_link_invalid") {
		t.Fatalf("an unknown link: %d %s, want 400 email_change_link_invalid", code, body)
	}
	code, _, body = f.call(t, http.MethodPost, "/api/auth/email/confirm", "", `{"token":"`+tok+`"}`)
	if code != http.StatusOK || !strings.Contains(body, `"email":"moved@example.com"`) {
		t.Fatalf("confirm: %d %s", code, body)
	}
	if got := f.meEmail(t, f.user.AccessToken); got != "moved@example.com" {
		t.Fatalf("GET /api/auth/me after the confirmation answers %s", got)
	}
	if code, _, body := f.call(t, http.MethodPost, "/api/auth/email/confirm", "", `{"token":"`+tok+`"}`); code != http.StatusBadRequest {
		t.Fatalf("a replayed link: %d %s, want 400", code, body)
	}
	notices := f.sentTo(fixtureEmail)
	if len(notices) != 1 || !strings.Contains(notices[0].TextBody, "moved@example.com") {
		t.Fatalf("the address left was not told: %+v", notices)
	}
	rows := awaitEvents(t, 1, func() ([]audit.Event, error) {
		return f.audit.ListPlatform(context.Background(), audit.Page{Action: "user.email_changed"})
	})
	if len(rows) != 1 || rows[0].TargetID != f.user.User.ID || rows[0].Meta["previous_email"] != fixtureEmail || rows[0].Meta["email"] != "moved@example.com" {
		t.Fatalf("audit rows = %+v", rows)
	}
	assertPersonalSpaceFollowed(t, rows[0].Meta, "movedexamplecom")
}

// assertPersonalSpaceFollowed checks a user.email_changed audit line names
// the personal organization and team that moved with the address (both
// registered from it, so both derived), each to slug, and no failure.
func assertPersonalSpaceFollowed(t *testing.T, meta map[string]any, slug string) {
	t.Helper()
	var lines []string
	switch v := meta["personal_space_renamed"].(type) {
	case []string:
		lines = v
	case []any:
		for _, l := range v {
			lines = append(lines, fmt.Sprint(l))
		}
	}
	if len(lines) != 2 || !strings.Contains(lines[0], "-> "+slug) || !strings.Contains(lines[1], "-> "+slug) {
		t.Fatalf("personal_space_renamed = %#v; want the org and the team moved to %s", meta["personal_space_renamed"], slug)
	}
	if e, ok := meta["personal_space_error"]; ok {
		t.Fatalf("personal_space_error = %v", e)
	}
}

// TestAPersonalAccessTokenChangesNoEmail: a personal access token is refused
// (403) at POST /api/me/email, and nothing is sent.
func TestAPersonalAccessTokenChangesNoEmail(t *testing.T) {
	f := newEmailChangeFixture(t, &recordingMailer{})
	code, pat := f.mintPAT(t, f.user.AccessToken, "ci")
	if code != http.StatusCreated {
		t.Fatalf("mint a PAT: %d", code)
	}
	code, _, body := f.call(t, http.MethodPost, "/api/me/email", pat,
		`{"new_email":"moved@example.com","current_password":"`+fixturePassword+`"}`)
	if code != http.StatusForbidden {
		t.Fatalf("a PAT asked for an email change: %d %s, want 403", code, body)
	}
	if n := len(f.mailer.messages()); n != 0 {
		t.Fatalf("the refused request sent %d message(s)", n)
	}
}

// TestEmailChangeRefusalsAreTyped: each refusal answers its status and
// error_code, the code the studio reads.
func TestEmailChangeRefusalsAreTyped(t *testing.T) {
	f := newEmailChangeFixture(t, &recordingMailer{})
	if _, err := f.svc.Register(context.Background(), "taken@example.com", fixturePassword, "", "", "ua", "ip"); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, body string
		status     int
		code       string
	}{
		{"wrong password", `{"new_email":"x@example.com","current_password":"nope"}`, http.StatusUnauthorized, ""},
		{"taken", `{"new_email":"TAKEN@example.com","current_password":"` + fixturePassword + `"}`, http.StatusConflict, "email_taken"},
		{"invalid", `{"new_email":"not an address","current_password":"` + fixturePassword + `"}`, http.StatusBadRequest, "invalid_email"},
		{"unchanged", `{"new_email":"` + fixtureEmail + `","current_password":"` + fixturePassword + `"}`, http.StatusBadRequest, "email_unchanged"},
		{"missing field", `{"new_email":"x@example.com"}`, http.StatusBadRequest, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, body := f.call(t, http.MethodPost, "/api/me/email", f.user.AccessToken, tc.body)
			if code != tc.status || (tc.code != "" && !strings.Contains(body, `"error_code":"`+tc.code+`"`)) {
				t.Fatalf("%d %s, want %d %s", code, body, tc.status, tc.code)
			}
		})
	}

	t.Run("no mailer", func(t *testing.T) {
		g := newEmailChangeFixture(t, &disabledServerMailer{})
		code, _, body := g.call(t, http.MethodPost, "/api/me/email", g.user.AccessToken,
			`{"new_email":"x@example.com","current_password":"`+fixturePassword+`"}`)
		if code != http.StatusConflict || !strings.Contains(body, "email_delivery_unavailable") {
			t.Fatalf("%d %s, want 409 email_delivery_unavailable", code, body)
		}
	})
}

// disabledServerMailer is a mailer whose sends never leave the process.
type disabledServerMailer struct{ recordingMailer }

func (*disabledServerMailer) Enabled() bool { return false }

// TestASuperAdminChangesAnEmailInOneWrite: the admin edit moves the address
// at once, notifies both addresses and audits the change; a refused address
// leaves the rest of the same edit unwritten.
func TestASuperAdminChangesAnEmailInOneWrite(t *testing.T) {
	f := newEmailChangeFixture(t, &recordingMailer{})
	admin := f.superAdmin(t)
	path := "/api/admin/users/" + f.user.User.ID

	code, _, body := f.call(t, http.MethodPatch, path, admin.AccessToken, `{"email":"admin@example.com","name":"Renamed"}`)
	if code != http.StatusConflict || !strings.Contains(body, "email_taken") {
		t.Fatalf("an address another account holds: %d %s, want 409 email_taken", code, body)
	}
	if u, _ := f.s.authStore().GetUser(context.Background(), f.user.User.ID); u.Name == "Renamed" || u.Email != fixtureEmail {
		t.Fatalf("the refused edit wrote part of itself: %+v", u)
	}

	code, _, body = f.call(t, http.MethodPatch, path, admin.AccessToken, `{"email":"Fixed@Example.com"}`)
	if code != http.StatusOK || !strings.Contains(body, `"email":"fixed@example.com"`) {
		t.Fatalf("admin change: %d %s", code, body)
	}
	if len(f.sentTo(fixtureEmail)) != 1 || len(f.sentTo("fixed@example.com")) != 1 {
		t.Fatalf("both addresses are told: old %d, new %d", len(f.sentTo(fixtureEmail)), len(f.sentTo("fixed@example.com")))
	}
	rows := awaitEvents(t, 1, func() ([]audit.Event, error) {
		return f.audit.ListPlatform(context.Background(), audit.Page{Action: "user.email_changed"})
	})
	if len(rows) != 1 || rows[0].ActorID != admin.User.ID || rows[0].Meta["by"] != "admin" {
		t.Fatalf("audit rows = %+v", rows)
	}
	assertPersonalSpaceFollowed(t, rows[0].Meta, "fixedexamplecom")
	if _, err := f.svc.Login(context.Background(), "fixed@example.com", fixturePassword, "ua", "ip"); err != nil {
		t.Fatalf("sign-in with the address the admin set: %v", err)
	}
}

// TestAdminEraseUserReachesEveryAddressTheAccountHeld: an account that
// changed its address is erased by every address it held — the note it
// wrote under the old one, the invitation and the audit rows naming the old
// one — and the old address is free again afterwards.
func TestAdminEraseUserReachesEveryAddressTheAccountHeld(t *testing.T) {
	f := newEraseFixture(t)
	ctx := context.Background()
	admin := f.superAdmin(t)
	userID := f.user.User.ID

	const runID = "erase-history-run"
	run, err := f.runs.CreateRun(ctx, runID, "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	run.TenantID = f.user.ActiveTeamID
	if err := f.runs.SaveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if code, _, body := f.call(t, http.MethodPost, "/api/runs/"+runID+"/notes", f.user.AccessToken, `{"body":"written under the old address"}`); code != http.StatusCreated || !strings.Contains(body, fixtureEmail) {
		t.Fatalf("note: %d %s", code, body)
	}
	if err := f.s.authStore().CreateInvitation(ctx, identity.Invitation{
		ID: "inv-old", TeamID: "ta", Email: fixtureEmail, Role: identity.RoleMember, TokenHash: "h-inv-old",
		InvitedBy: admin.User.ID, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().Add(time.Hour).UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	digest, ok := f.svc.SubjectDigest(fixtureEmail)
	if !ok {
		t.Fatal("SubjectDigest: the active key is not in the key set")
	}
	for _, e := range []audit.Event{
		{ID: "old-1", Scope: audit.ScopeTenant, TenantID: "o1", ActorID: admin.User.ID, Action: "org_invitation.created", Target: "invitation", TargetID: "inv-old", IP: "10.0.0.3", UserAgent: "ua-admin", Meta: map[string]any{"email": fixtureEmail}, CreatedAt: time.Now().UTC()},
		{ID: "old-2", Scope: audit.ScopePlatform, Action: "auth.login.failed", IP: "10.0.0.5", UserAgent: "ua-attempt", Meta: map[string]any{"reason": "unknown_account", "subject_hash": digest}, CreatedAt: time.Now().UTC()},
	} {
		if err := f.audit.Insert(ctx, e); err != nil {
			t.Fatal(err)
		}
	}

	if code, _, body := f.call(t, http.MethodPatch, "/api/admin/users/"+userID, admin.AccessToken, `{"email":"now@example.com"}`); code != http.StatusOK {
		t.Fatalf("move the account: %d %s", code, body)
	}
	// The change's own line names both addresses; landed before the
	// erasure, so the scrub below has it to find.
	if rows := f.platformEvents(t, "user.email_changed", 1); len(rows) != 1 {
		t.Fatalf("the change wrote %d audit line(s), want 1", len(rows))
	}

	code, out, body := f.erase(t, admin.AccessToken, userID)
	if code != http.StatusOK {
		t.Fatalf("erase: %d %s", code, body)
	}
	if out.RunNotesReattributed != 1 {
		t.Fatalf("run_notes_reattributed = %d, want the note written under the old address", out.RunNotesReattributed)
	}
	if code, _, body := f.call(t, http.MethodGet, "/api/runs/"+runID+"/notes", admin.AccessToken, ""); code != http.StatusOK || strings.Contains(strings.ToLower(body), fixtureEmail) {
		t.Fatalf("the notes after the erasure: %d %s, want no old address", code, body)
	}
	if _, err := f.s.authStore().GetInvitation(ctx, "inv-old"); err == nil {
		t.Fatal("the invitation addressed to the old address survived the erasure")
	}
	for _, id := range []string{"old-1", "old-2"} {
		evs, err := f.audit.ListPlatform(ctx, audit.Page{})
		if err != nil {
			t.Fatal(err)
		}
		tenant, err := f.audit.ListByTenant(ctx, "o1", audit.Page{})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range append(evs, tenant...) {
			if e.ID != id {
				continue
			}
			if _, has := e.Meta["email"]; has {
				t.Fatalf("audit row %s still names the old address: %+v", id, e.Meta)
			}
			if _, has := e.Meta["subject_hash"]; has {
				t.Fatalf("audit row %s still carries the old address's digest: %+v", id, e.Meta)
			}
		}
	}
	changed, err := f.audit.ListPlatform(ctx, audit.Page{Action: "user.email_changed"})
	if err != nil || len(changed) != 1 {
		t.Fatalf("the change's audit line: %+v (%v)", changed, err)
	}
	for _, k := range []string{"email", "previous_email"} {
		if _, has := changed[0].Meta[k]; has {
			t.Fatalf("the change's audit line still carries %s after the erasure: %+v", k, changed[0].Meta)
		}
	}
	if _, err := f.svc.Register(ctx, fixtureEmail, fixturePassword, "", "", "ua", "ip"); err != nil {
		t.Fatalf("the old address of the erased account is not free again: %v", err)
	}
}

// TestASuperAdminTokenMovesNotItsOwnAddress: a super-admin's personal access
// token may move another account's address, never its own — its own address
// would let a password reset mint a password the token may not mint, as
// reset-password refuses it. The super-admin's session may.
func TestASuperAdminTokenMovesNotItsOwnAddress(t *testing.T) {
	f := newEmailChangeFixture(t, &recordingMailer{})
	admin := f.superAdmin(t)
	code, pat := f.mintPAT(t, admin.AccessToken, "ci")
	if code != http.StatusCreated {
		t.Fatalf("mint a PAT: %d", code)
	}
	self := "/api/admin/users/" + admin.User.ID
	if code, _, body := f.call(t, http.MethodPatch, self, pat, `{"email":"attacker@evil.example"}`); code != http.StatusForbidden {
		t.Fatalf("a super-admin's token moved its own address: %d %s, want 403", code, body)
	}
	if u, _ := f.s.authStore().GetUser(context.Background(), admin.User.ID); u.Email != "admin@example.com" {
		t.Fatalf("the refused move wrote the address: %s", u.Email)
	}
	if code, _, body := f.call(t, http.MethodPatch, "/api/admin/users/"+f.user.User.ID, pat, `{"email":"moved-by-token@example.com"}`); code != http.StatusOK {
		t.Fatalf("control: the token could not move another account's address: %d %s", code, body)
	}
	if code, _, body := f.call(t, http.MethodPatch, self, admin.AccessToken, `{"email":"admin-new@example.com"}`); code != http.StatusOK {
		t.Fatalf("control: the super-admin's session could not move its own address: %d %s", code, body)
	}
}

// TestAnAdminEditRefusedOnItsStatusEndsNoLink: the email half of the admin
// edit ends the account's pending links, so it runs after every other check:
// a request refused on its status leaves them standing.
func TestAnAdminEditRefusedOnItsStatusEndsNoLink(t *testing.T) {
	f := newEmailChangeFixture(t, &recordingMailer{})
	admin := f.superAdmin(t)
	if code, _, body := f.call(t, http.MethodPost, "/api/me/email", f.user.AccessToken,
		`{"new_email":"pending@example.com","current_password":"`+fixturePassword+`"}`); code != http.StatusAccepted {
		t.Fatalf("request: %d %s", code, body)
	}
	tok := f.linkToken(t, "pending@example.com")
	if code, _, body := f.call(t, http.MethodPatch, "/api/admin/users/"+f.user.User.ID, admin.AccessToken, `{"email":"admin-set@example.com","status":"bogus"}`); code != http.StatusBadRequest {
		t.Fatalf("an invalid status: %d %s, want 400", code, body)
	}
	if code, _, body := f.call(t, http.MethodPost, "/api/auth/email/confirm", "", `{"token":"`+tok+`"}`); code != http.StatusOK {
		t.Fatalf("the refused admin edit ended the pending link: %d %s", code, body)
	}
}

// TestAWrongPasswordAtAnEmailChangeIsAuditedAsARefusedProof: the request's
// current-password proof is the sign-in's, and a wrong one is recorded as
// its refusal.
func TestAWrongPasswordAtAnEmailChangeIsAuditedAsARefusedProof(t *testing.T) {
	f := newEmailChangeFixture(t, &recordingMailer{})
	if code, _, body := f.call(t, http.MethodPost, "/api/me/email", f.user.AccessToken,
		`{"new_email":"x@example.com","current_password":"nope"}`); code != http.StatusUnauthorized {
		t.Fatalf("%d %s", code, body)
	}
	rows := awaitEvents(t, 1, func() ([]audit.Event, error) {
		return f.audit.ListPlatform(context.Background(), audit.Page{Action: "auth.login.failed"})
	})
	if len(rows) != 1 || rows[0].Meta["flow"] != "email_change" || rows[0].Meta["reason"] != "bad_password" {
		t.Fatalf("refusal rows = %+v", rows)
	}
}

// TestATokenSpendsNotTheOwnersProofBucket: a personal access token, refused
// at the proof routes, is refused before their limiter — the bucket is the
// account's, and the owner's own session shares it.
func TestATokenSpendsNotTheOwnersProofBucket(t *testing.T) {
	f := newEmailChangeFixture(t, &recordingMailer{})
	code, pat := f.mintPAT(t, f.user.AccessToken, "ci")
	if code != http.StatusCreated {
		t.Fatalf("mint a PAT: %d", code)
	}
	for i := 0; i < 8; i++ {
		path := "/api/me/email"
		body := `{"new_email":"x@example.com","current_password":"` + fixturePassword + `"}`
		if i%2 == 1 {
			path, body = "/api/me/password", `{"current_password":"`+fixturePassword+`","new_password":"another-password-1"}`
		}
		if code, _, resp := f.call(t, http.MethodPost, path, pat, body); code != http.StatusForbidden {
			t.Fatalf("token request #%d at %s: %d %s, want 403", i+1, path, code, resp)
		}
	}
	if code, _, body := f.call(t, http.MethodPost, "/api/me/email", f.user.AccessToken,
		`{"new_email":"mine@example.com","current_password":"`+fixturePassword+`"}`); code != http.StatusAccepted {
		t.Fatalf("the owner's own request after the token's: %d %s, want 202", code, body)
	}
}

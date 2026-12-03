package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/identity"
)

// notAMailbox are addresses no mailbox answers to: a bare word, a display
// name, a list, a missing local part, a missing domain.
var notAMailbox = []string{
	"not-an-address",
	"Someone <someone@example.test>",
	"a@example.test, b@example.test",
	"@example.test",
	"someone@",
}

// TestRegisterRefusesAnAddressThatIsNotAMailbox: registration, open or by
// invitation, refuses an address that does not parse as one bare mailbox
// (identity.ValidateEmail) before anything is written, and a bare mailbox
// registers normalized.
func TestRegisterRefusesAnAddressThatIsNotAMailbox(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []SignupMode{SignupOpen, SignupInviteOnly} {
		svc := newTestService(t, mode)
		for _, addr := range notAMailbox {
			_, err := svc.Register(ctx, addr, "a-long-enough-password", "", "an-invitation-token", "ua", "ip")
			if !errors.Is(err, identity.ErrInvalidEmail) {
				t.Fatalf("signup mode %v: Register(%q) = %v; want identity.ErrInvalidEmail", mode, addr, err)
			}
			if _, gerr := svc.store.GetUserByEmail(ctx, identity.NormalizeEmail(addr)); !errors.Is(gerr, identity.ErrNotFound) {
				t.Fatalf("signup mode %v: Register(%q) refused, yet the store reads the address: %v", mode, addr, gerr)
			}
		}
	}
	svc := newTestService(t, SignupOpen)
	res, err := svc.Register(ctx, "  Someone@Example.TEST ", "a-long-enough-password", "", "", "ua", "ip")
	if err != nil {
		t.Fatalf("Register of a bare mailbox: %v", err)
	}
	if res.User.Email != "someone@example.test" {
		t.Fatalf("registered address = %q; want it normalized to someone@example.test", res.User.Email)
	}
}

// TestInvitationRefusesAnAddressThatIsNotAMailbox: both invitation mints —
// the token handed back and the token mailed only — refuse an address no
// account can hold, before the row is written, and mint a bare mailbox
// normalized.
func TestInvitationRefusesAnAddressThatIsNotAMailbox(t *testing.T) {
	f, _, emailedCtx := newEmailedFixture(t, time.Time{})
	mintCtx := mintVerdictCtx(context.Background())
	for _, addr := range notAMailbox {
		req := InvitationRequest{TeamID: "team-x", Email: addr, Role: identity.RoleMember, InvitedBy: f.inviter.ID}
		if _, _, err := f.svc.CreateInvitation(mintCtx, req); !errors.Is(err, identity.ErrInvalidEmail) {
			t.Fatalf("CreateInvitation(%q) = %v; want identity.ErrInvalidEmail", addr, err)
		}
		if _, err := f.svc.CreateEmailedInvitation(emailedCtx, req); !errors.Is(err, identity.ErrInvalidEmail) {
			t.Fatalf("CreateEmailedInvitation(%q) = %v; want identity.ErrInvalidEmail", addr, err)
		}
	}
	invs, err := f.svc.store.ListInvitationsByTeam(context.Background(), "team-x")
	if err != nil {
		t.Fatalf("ListInvitationsByTeam: %v", err)
	}
	if len(invs) != 0 {
		t.Fatalf("refused invitations left %d rows: %+v", len(invs), invs)
	}
	_, inv, err := f.svc.CreateInvitation(mintCtx, InvitationRequest{TeamID: "team-x", Email: " Invitee@Example.ORG ", Role: identity.RoleMember, InvitedBy: f.inviter.ID})
	if err != nil {
		t.Fatalf("CreateInvitation of a bare mailbox: %v", err)
	}
	if inv.Email != "invitee@example.org" {
		t.Fatalf("invitation address = %q; want it normalized to invitee@example.org", inv.Email)
	}
}

// TestProvisioningHoldsANewAccountToTheAddressRule: CreateUserAndPersonalTeam
// (the bootstrap admin) refuses to create an account under an address that is
// not a bare mailbox, and still answers an account that already exists under
// one, as it is: the rule binds what is written now, not what was.
func TestProvisioningHoldsANewAccountToTheAddressRule(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t, SignupOpen)
	if _, _, err := svc.CreateUserAndPersonalTeam(ctx, "admin", "Bootstrap admin", "a-long-enough-password", true, identity.UserStatusActive); !errors.Is(err, identity.ErrInvalidEmail) {
		t.Fatalf("CreateUserAndPersonalTeam(%q) = %v; want identity.ErrInvalidEmail", "admin", err)
	}
	if _, err := svc.store.GetUserByEmail(ctx, "admin"); !errors.Is(err, identity.ErrNotFound) {
		t.Fatalf("the refused provisioning left an account: %v", err)
	}
	now := time.Now().UTC()
	if _, err := svc.store.CreateUser(ctx, identity.User{ID: "legacy", Email: "legacy-admin", Status: identity.UserStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("seed an account created before the rule: %v", err)
	}
	got, _, err := svc.CreateUserAndPersonalTeam(ctx, "legacy-admin", "Bootstrap admin", "a-long-enough-password", true, identity.UserStatusActive)
	if err != nil || got.ID != "legacy" {
		t.Fatalf("CreateUserAndPersonalTeam of an existing account = %+v, %v; want the account legacy as it is", got, err)
	}
}

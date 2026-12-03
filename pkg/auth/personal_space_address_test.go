package auth

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/identity"
)

// personalSpaceOf creates account id's personal organization and team the way
// a registration does (createPersonalTeam), and answers them.
func personalSpaceOf(t *testing.T, f *emailChangeFixture, id string) (identity.Org, identity.Team) {
	t.Helper()
	space, err := f.svc.createPersonalTeam(context.Background(), f.user(t, id))
	if err != nil {
		t.Fatalf("create the personal space of %s: %v", id, err)
	}
	return f.orgOf(t, space.orgID), space.team
}

func (f *emailChangeFixture) orgOf(t *testing.T, id string) identity.Org {
	t.Helper()
	o, err := f.store.GetOrg(context.Background(), id)
	if err != nil {
		t.Fatalf("read org %s: %v", id, err)
	}
	return o
}

func (f *emailChangeFixture) teamOf(t *testing.T, id string) identity.Team {
	t.Helper()
	tm, err := f.store.GetTeam(context.Background(), id)
	if err != nil {
		t.Fatalf("read team %s: %v", id, err)
	}
	return tm
}

// TestAConfirmedChangeMovesThePersonalSpaceDerivedFromTheAddress: the slug and
// the name a registration derived from the address left move to the ones the
// new address derives, on the personal organization and team both, and the
// result names them.
func TestAConfirmedChangeMovesThePersonalSpaceDerivedFromTheAddress(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	org, team := personalSpaceOf(t, f, "u1")
	if org.Slug != "oldexampleorg" || org.Name != "old@example.org" || team.Slug != "oldexampleorg" || team.Name != "old@example.org" {
		t.Fatalf("the personal space a registration derives: org %q/%q, team %q/%q", org.Slug, org.Name, team.Slug, team.Name)
	}

	res, err := f.svc.ConfirmEmailChange(context.Background(), f.request(t, "new@example.org"))
	if err != nil {
		t.Fatalf("ConfirmEmailChange: %v", err)
	}
	if res.PersonalSpaceErr != nil {
		t.Fatalf("PersonalSpaceErr = %v", res.PersonalSpaceErr)
	}
	if o := f.orgOf(t, org.ID); o.Slug != "newexampleorg" || o.Name != "new@example.org" {
		t.Fatalf("personal org after the change: slug %q, name %q; want newexampleorg, new@example.org", o.Slug, o.Name)
	}
	if tm := f.teamOf(t, team.ID); tm.Slug != "newexampleorg" || tm.Name != "new@example.org" {
		t.Fatalf("personal team after the change: slug %q, name %q; want newexampleorg, new@example.org", tm.Slug, tm.Name)
	}
	if len(res.PersonalSpaceRenamed) != 2 {
		t.Fatalf("PersonalSpaceRenamed = %v; want the org and the team", res.PersonalSpaceRenamed)
	}
}

// TestAPersonalSpaceItsOwnerRenamedStays: a slug and a name that are not the
// derived ones were chosen, and the address change leaves them.
func TestAPersonalSpaceItsOwnerRenamedStays(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	ctx := context.Background()
	org, team := personalSpaceOf(t, f, "u1")
	slug, name := "my-space", "My space"
	if _, err := f.store.PatchOrg(ctx, org.ID, identity.OrgPatch{Slug: &slug, Name: &name}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.PatchTeam(ctx, team.ID, identity.TeamPatch{Slug: &slug, Name: &name}); err != nil {
		t.Fatal(err)
	}
	renamed, err := f.svc.FollowAddressInPersonalSpace(ctx, "u1", "old@example.org", "new@example.org")
	if err != nil || len(renamed) != 0 {
		t.Fatalf("FollowAddressInPersonalSpace = %v, %v; want nothing renamed", renamed, err)
	}
	if o := f.orgOf(t, org.ID); o.Slug != slug || o.Name != name {
		t.Fatalf("a chosen org slug/name moved: %q/%q", o.Slug, o.Name)
	}
	if tm := f.teamOf(t, team.ID); tm.Slug != slug || tm.Name != name {
		t.Fatalf("a chosen team slug/name moved: %q/%q", tm.Slug, tm.Name)
	}
}

// TestTheRenameReadsACollisionSlugAndTakesTheNextFreeOne: a registration that
// met a taken slug derived a -N variant, which is still the address's; the
// rename meets a taken slug too and takes the next variant.
func TestTheRenameReadsACollisionSlugAndTakesTheNextFreeOne(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	ctx := context.Background()
	now := time.Now().UTC()
	for _, s := range []string{"oldexampleorg", "newexampleorg"} {
		if _, err := f.store.CreateOrg(ctx, identity.Org{ID: "taken-" + s, Name: s, Slug: s, CreatedBy: "someone", CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	org, _ := personalSpaceOf(t, f, "u1")
	if org.Slug != "oldexampleorg-2" {
		t.Fatalf("the registration's slug = %q; want oldexampleorg-2", org.Slug)
	}
	if _, err := f.svc.FollowAddressInPersonalSpace(ctx, "u1", "old@example.org", "new@example.org"); err != nil {
		t.Fatal(err)
	}
	if o := f.orgOf(t, org.ID); o.Slug != "newexampleorg-2" {
		t.Fatalf("org slug after the change = %q; want newexampleorg-2", o.Slug)
	}
}

// TestANamedAccountKeepsItsSpaceName: an account with a name had its space
// named after it, not after its address: the slug moves, the name stays.
func TestANamedAccountKeepsItsSpaceName(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	ctx := context.Background()
	name := "Ada"
	if _, err := f.store.PatchUser(ctx, "u1", identity.UserPatch{Name: &name}); err != nil {
		t.Fatal(err)
	}
	org, _ := personalSpaceOf(t, f, "u1")
	if _, err := f.svc.FollowAddressInPersonalSpace(ctx, "u1", "old@example.org", "new@example.org"); err != nil {
		t.Fatal(err)
	}
	if o := f.orgOf(t, org.ID); o.Slug != "newexampleorg" || o.Name != "Ada's team" {
		t.Fatalf("org after the change: %q/%q; want newexampleorg, Ada's team", o.Slug, o.Name)
	}
}

// TestAnotherAccountsPersonalSpaceIsNotRenamed: the account is a member of a
// personal space another account created, whose slug and name even read as
// derived from the address left: it is that account's, and stays.
func TestAnotherAccountsPersonalSpaceIsNotRenamed(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	ctx := context.Background()
	now := time.Now().UTC()
	o := identity.Org{ID: "org-of-u2", Name: "old@example.org", Slug: "oldexampleorg", CreatedBy: "u2", Personal: true, CreatedAt: now, UpdatedAt: now}
	if _, err := f.store.CreateOrg(ctx, o); err != nil {
		t.Fatal(err)
	}
	tm := identity.Team{ID: "team-of-u2", OrgID: o.ID, Name: "old@example.org", Slug: "oldexampleorg", CreatedBy: "u2", Personal: true, CreatedAt: now, UpdatedAt: now}
	if _, err := f.store.CreateTeam(ctx, tm); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertOrgMembership(ctx, identity.OrgMembership{UserID: "u1", OrgID: o.ID, Role: identity.OrgRoleMember, JoinedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertMembership(ctx, identity.Membership{UserID: "u1", TeamID: tm.ID, Role: identity.RoleMember, JoinedAt: now}); err != nil {
		t.Fatal(err)
	}
	renamed, err := f.svc.FollowAddressInPersonalSpace(ctx, "u1", "old@example.org", "new@example.org")
	if err != nil || len(renamed) != 0 {
		t.Fatalf("FollowAddressInPersonalSpace = %v, %v; want nothing renamed", renamed, err)
	}
	if got := f.orgOf(t, o.ID); got.Slug != "oldexampleorg" || got.Name != "old@example.org" {
		t.Fatalf("another account's personal org moved: %q/%q", got.Slug, got.Name)
	}
	if got := f.teamOf(t, tm.ID); got.Slug != "oldexampleorg" || got.Name != "old@example.org" {
		t.Fatalf("another account's personal team moved: %q/%q", got.Slug, got.Name)
	}
}

// patchOrgFails is an identity store whose organization writes fail.
type patchOrgFails struct{ identity.Store }

var errOrgWriteFails = errors.New("org write fails")

func (patchOrgFails) PatchOrg(context.Context, string, identity.OrgPatch) (identity.Org, error) {
	return identity.Org{}, errOrgWriteFails
}

// TestARenameThatFailsIsAnsweredNotUndone: the address change is committed
// before the personal space moves, so a write that fails there leaves the
// change in place and is answered beside what did move, for the audit line.
func TestARenameThatFailsIsAnsweredNotUndone(t *testing.T) {
	f := newEmailChangeFixture(t, func(c *Config) { c.Store = patchOrgFails{Store: c.Store} })
	org, team := personalSpaceOf(t, f, "u1")
	res, err := f.svc.ConfirmEmailChange(context.Background(), f.request(t, "new@example.org"))
	if err != nil {
		t.Fatalf("ConfirmEmailChange: %v", err)
	}
	if u := f.user(t, "u1"); u.Email != "new@example.org" {
		t.Fatalf("the address change was undone: %q", u.Email)
	}
	if !errors.Is(res.PersonalSpaceErr, errOrgWriteFails) {
		t.Fatalf("PersonalSpaceErr = %v; want the org write's failure", res.PersonalSpaceErr)
	}
	if o := f.orgOf(t, org.ID); o.Slug != "oldexampleorg" {
		t.Fatalf("org slug = %q after a failed write", o.Slug)
	}
	if tm := f.teamOf(t, team.ID); tm.Slug != "newexampleorg" || len(res.PersonalSpaceRenamed) != 1 {
		t.Fatalf("team slug %q, renamed %v; want the team moved despite the org", tm.Slug, res.PersonalSpaceRenamed)
	}
}

// patchOrgFailsWhile is an identity store whose organization writes fail
// while fail is set.
type patchOrgFailsWhile struct {
	identity.Store
	fail *atomic.Bool
}

func (s patchOrgFailsWhile) PatchOrg(ctx context.Context, id string, p identity.OrgPatch) (identity.Org, error) {
	if s.fail.Load() {
		return identity.Org{}, errOrgWriteFails
	}
	return s.Store.PatchOrg(ctx, id, p)
}

// TestARenameThatFailedOnceIsMadeAtTheNextChange: a rename that failed at one
// change leaves a slug derived from an address the account has since left
// twice; the next change still reads it as derived — from the address
// history, not only the address just left — and moves it.
func TestARenameThatFailedOnceIsMadeAtTheNextChange(t *testing.T) {
	fail := &atomic.Bool{}
	f := newEmailChangeFixture(t, func(c *Config) { c.Store = patchOrgFailsWhile{Store: c.Store, fail: fail} })
	ctx := context.Background()
	org, _ := personalSpaceOf(t, f, "u1")

	fail.Store(true)
	res, err := f.svc.ConfirmEmailChange(ctx, f.request(t, "mid@example.org"))
	if err != nil || !errors.Is(res.PersonalSpaceErr, errOrgWriteFails) {
		t.Fatalf("first change: %v, PersonalSpaceErr %v; want the org write's failure", err, res.PersonalSpaceErr)
	}
	if o := f.orgOf(t, org.ID); o.Slug != "oldexampleorg" {
		t.Fatalf("org slug after the failed rename = %q", o.Slug)
	}

	fail.Store(false)
	if _, err := f.svc.ConfirmEmailChange(ctx, f.request(t, "new@example.org")); err != nil {
		t.Fatalf("second change: %v", err)
	}
	if o := f.orgOf(t, org.ID); o.Slug != "newexampleorg" || o.Name != "new@example.org" {
		t.Fatalf("org after the second change: %q/%q; want newexampleorg, new@example.org", o.Slug, o.Name)
	}
}

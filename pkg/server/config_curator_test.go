package server

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/SocialGouv/iterion/pkg/identity"
)

func TestCuratorLiveStandingAndBotBoundary(t *testing.T) {
	s := newOrgTestServer(t)
	seedTeam(t, s, "t1", "acme")
	ctx := context.Background()
	id := seedTeamMember(t, s, ctx, "curator", identity.RoleConfigCurator)
	if !s.canEditConfigShares(ctx, id, "t1") || s.canEditBots(ctx, id, "t1") || s.canManageTeam(ctx, id, "t1") || s.canViewTeam(ctx, id, "t1") {
		t.Fatal("curator must edit configuration only")
	}
	if s.canEditConfigShares(ctx, id, "other-team") {
		t.Fatal("cross-team grant")
	}
	// An old operator JWT cannot bypass a current curator membership.
	id.Role = identity.RoleAdmin
	w := httptest.NewRecorder()
	if _, ok := s.stampAuthedContext(w, httptest.NewRequest("GET", "/api/runs", nil), id); ok || w.Code != 403 {
		t.Fatalf("stale operator token: %d", w.Code)
	}
	// The configuration grant is also read live, not taken from the curator JWT.
	id.Role = identity.RoleConfigCurator
	if err := s.authStore().UpsertMembership(ctx, identity.Membership{UserID: id.UserID, TeamID: "t1", Role: identity.RoleViewer}); err != nil {
		t.Fatal(err)
	}
	if s.canEditConfigShares(ctx, id, "t1") {
		t.Fatal("revoked curator token still grants editing")
	}
}

func TestCuratorRetainsIndependentOrgAdminRights(t *testing.T) {
	s := newOrgTestServer(t)
	seedTeam(t, s, "t1", "acme")
	ctx := context.Background()
	id := seedTeamMember(t, s, ctx, "curator-admin", identity.RoleConfigCurator)
	team, err := s.authStore().GetTeam(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	seedOrg(t, s, "org-curator", "org-curator")
	team.OrgID = "org-curator"
	if err = s.authStore().UpdateTeam(ctx, team); err != nil {
		t.Fatal(err)
	}
	if err = s.authStore().UpsertOrgMembership(ctx, identity.OrgMembership{UserID: id.UserID, OrgID: team.OrgID, Role: identity.OrgRoleAdmin}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if !s.allowCuratorRequest(w, httptest.NewRequest("GET", "/api/runs", nil), id) {
		t.Fatalf("independent org-admin grant blocked: %d", w.Code)
	}
}

func TestCuratorNavigationWithoutOrgMembership(t *testing.T) {
	s := newOrgTestServer(t)
	ctx := context.Background()
	seedOrg(t, s, "org-vigie", "vigie")
	for _, id := range []string{"t1", "private"} {
		seedTeam(t, s, id, id)
		team, _ := s.authStore().GetTeam(ctx, id)
		team.OrgID = "org-vigie"
		if err := s.authStore().UpdateTeam(ctx, team); err != nil {
			t.Fatal(err)
		}
	}
	id := seedTeamMember(t, s, ctx, "curator-navigation", identity.RoleConfigCurator)
	tree, err := s.buildOrgTree(ctx, id.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tree) != 1 || tree[0].OrgRole != "" || len(tree[0].Teams) != 1 || tree[0].Teams[0].TeamID != "t1" {
		t.Fatalf("navigation leaked grants: %#v", tree)
	}
	if s.canViewOrg(ctx, id, "org-vigie") {
		t.Fatal("navigation container granted org read")
	}
	memberships, err := s.authStore().ListOrgMembershipsByUser(ctx, id.UserID)
	if err != nil || len(memberships) != 0 {
		t.Fatal("navigation must not create org membership")
	}
}

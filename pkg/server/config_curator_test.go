package server

import (
	"context"
	"net/http"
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

func TestCuratorOrgAdminRunReads(t *testing.T) {
	s, _ := newRunScopeServer(t)
	id := caller("u-orgadmin", "tenant-A")
	id.Role = identity.RoleConfigCurator
	before, _, _ := scoped(t, s, "GET", "/api/runs/run-1", id)
	if before != 200 {
		t.Fatalf("before curator grant: %d", before)
	}
	if err := s.authStore().UpsertMembership(context.Background(), identity.Membership{UserID: id.UserID, TeamID: "tenant-A", Role: identity.RoleConfigCurator}); err != nil {
		t.Fatal(err)
	}
	after, _, _ := scoped(t, s, "GET", "/api/runs/run-1", id)
	t.Logf("independent org-admin before curator grant=%d after=%d", before, after)
	if after != 200 {
		t.Fatalf("curator grant removed independent org-admin run-read permission: %d", after)
	}
}

func TestCuratorByIDBoundaries(t *testing.T) {
	for _, orgAdmin := range []bool{false, true} {
		s, _ := newRunScopeServer(t)
		user := "u-member-a"
		if orgAdmin {
			user = "u-orgadmin"
		}
		if err := s.authStore().UpsertMembership(context.Background(), identity.Membership{UserID: user, TeamID: "tenant-A", Role: identity.RoleConfigCurator}); err != nil {
			t.Fatal(err)
		}
		id := caller(user, "tenant-A")
		id.Role = identity.RoleConfigCurator
		code, _, _ := scoped(t, s, "GET", "/api/runs/run-1", id)
		want := 404
		if orgAdmin {
			want = 200
		}
		if code != want {
			t.Errorf("orgAdmin=%v got %d want %d", orgAdmin, code, want)
		}
		// Even an independently authorized reader must not gain mutations.
		code, _, _ = scoped(t, s, "POST", "/api/runs/run-1/cancel", id)
		if code == 200 {
			t.Fatal("curator read lineage unexpectedly mutates run")
		}
		id.TeamPin = "tenant-B"
		code, _, _ = scoped(t, s, "GET", "/api/runs/run-1", id)
		if code != 404 {
			t.Fatalf("cross-team pin bypass: %d", code)
		}
	}
}

func TestCuratorOrgAdminHTTP(t *testing.T) {
	s, _ := newRunScopeServer(t)
	ts := fullStack(t, s)
	id := caller("u-orgadmin", "tenant-A")
	id.Role = identity.RoleAdmin
	tok, _, err := s.signer.IssueAccess(id)
	if err != nil {
		t.Fatal(err)
	}
	get := func() int {
		req, _ := http.NewRequest("GET", ts.URL+"/api/runs/run-1", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		return res.StatusCode
	}
	before := get()
	if before != 200 {
		t.Fatalf("before=%d", before)
	}
	if err = s.authStore().UpsertMembership(context.Background(), identity.Membership{UserID: id.UserID, TeamID: "tenant-A", Role: identity.RoleConfigCurator}); err != nil {
		t.Fatal(err)
	}
	after := get()
	t.Logf("HTTP GET /api/runs/run-1 before=%d after=%d", before, after)
	if after != 200 {
		t.Fatalf("independent org-admin lost run read: %d", after)
	}
}

func TestCuratorOrgSharedDoesNotGrantRunRead(t *testing.T) {
	s, _ := newRunScopeServer(t)
	ctx := context.Background()
	org := identity.RunVisibilityOrg
	if _, err := s.authStore().PatchTeam(ctx, "tenant-A", identity.TeamPatch{RunVisibility: &org}); err != nil {
		t.Fatal(err)
	}
	if err := s.authStore().UpsertMembership(ctx, identity.Membership{UserID: "u-member-a", TeamID: "tenant-A", Role: identity.RoleConfigCurator}); err != nil {
		t.Fatal(err)
	}
	if err := s.authStore().UpsertOrgMembership(ctx, identity.OrgMembership{UserID: "u-member-a", OrgID: "org-1", Role: identity.OrgRoleMember}); err != nil {
		t.Fatal(err)
	}
	id := caller("u-member-a", "tenant-A")
	id.Role = identity.RoleConfigCurator
	if code, _, _ := scoped(t, s, "GET", "/api/runs/run-1", id); code != 404 {
		t.Fatalf("curator org-member rides org-shared: %d", code)
	}
	// The independent grant is read live and loses its reach when downgraded.
	if err := s.authStore().UpsertMembership(ctx, identity.Membership{UserID: "u-orgadmin", TeamID: "tenant-A", Role: identity.RoleConfigCurator}); err != nil {
		t.Fatal(err)
	}
	id = caller("u-orgadmin", "tenant-A")
	id.Role = identity.RoleConfigCurator
	if code, _, _ := scoped(t, s, "GET", "/api/runs/run-1", id); code != 200 {
		t.Fatalf("org-admin read refused: %d", code)
	}
	if err := s.authStore().UpsertOrgMembership(ctx, identity.OrgMembership{UserID: "u-orgadmin", OrgID: "org-1", Role: identity.OrgRoleMember}); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := scoped(t, s, "GET", "/api/runs/run-1", id); code != 404 {
		t.Fatalf("downgraded curator still reads: %d", code)
	}
}

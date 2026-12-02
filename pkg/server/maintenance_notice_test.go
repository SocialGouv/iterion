package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/auth"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/platformcfg"
)

// maintenanceNoticePath is the route the studio banner polls.
const maintenanceNoticePath = "/api/me/maintenance"

// noticeServer is a cloud server with the maintenance store wired, and a
// bearer for a team member who is not a super-admin.
func noticeServer(t *testing.T, st platformcfg.Store[platformcfg.Maintenance]) (*Server, string) {
	t.Helper()
	signer, err := auth.NewJWTSigner(base64.RawStdEncoding.EncodeToString(make([]byte, 32)), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	s := New(Config{Mode: "cloud", MaintenanceSettings: st,
		AuthService: newOrgTestServer(t).authSvc, AuthSigner: signer}, iterlog.Nop())
	member, _, err := signer.IssueAccess(auth.Identity{UserID: "member", TeamID: "team"})
	if err != nil {
		t.Fatal(err)
	}
	return s, member
}

// serveNotice drives the whole handler chain the server serves — the auth
// middleware and its tenant choke included — not the bare mux.
func serveNotice(s *Server, method, path, bearer, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	return w
}

// A member who is not a super-admin reads the armed fence: the flag, the
// instant and the reason, and nothing else — never who armed it.
func TestMaintenanceNoticeArmedForAMember(t *testing.T) {
	st := platformcfg.NewMemoryStore[platformcfg.Maintenance]()
	if err := st.Put(context.Background(), platformcfg.Maintenance{FenceLaunches: true, Reason: "v8 migration window", UpdatedBy: "operator-id"}); err != nil {
		t.Fatal(err)
	}
	rec, err := st.Get(context.Background())
	if err != nil || rec == nil {
		t.Fatalf("stored record = %+v, %v", rec, err)
	}
	s, member := noticeServer(t, st)

	w := serveNotice(s, "GET", maintenanceNoticePath, member, "")
	if w.Code != http.StatusOK {
		t.Fatalf("member GET = %d %s", w.Code, w.Body.String())
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &fields); err != nil {
		t.Fatalf("decode %s: %v", w.Body.String(), err)
	}
	if len(fields) != 3 || fields["fence_launches"] == nil || fields["since"] == nil || fields["reason"] == nil {
		t.Fatalf("notice exposes %s, want exactly fence_launches, since and reason", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "operator-id") {
		t.Fatalf("notice leaks the author: %s", w.Body.String())
	}
	var got maintenanceNotice
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.FenceLaunches || got.Reason != "v8 migration window" || got.Since == nil || !got.Since.Equal(rec.UpdatedAt) {
		t.Fatalf("notice = %+v, want armed since %s with the reason", got, rec.UpdatedAt)
	}
}

// A signed-in caller with no active team reads the armed fence too: the
// restricted studio shell and a team-less super-admin mount the banner, and
// the notice reads no tenant data.
func TestMaintenanceNoticeArmedForATeamlessCaller(t *testing.T) {
	st := platformcfg.NewMemoryStore[platformcfg.Maintenance]()
	if err := st.Put(context.Background(), platformcfg.Maintenance{FenceLaunches: true, Reason: "v8 migration window", UpdatedBy: "operator-id"}); err != nil {
		t.Fatal(err)
	}
	s, _ := noticeServer(t, st)
	for name, id := range map[string]auth.Identity{
		"no team": {UserID: "submitter"},
		// "admin" is the active super-admin newOrgTestServer seeds: the
		// identity middleware re-derives the claim from that account.
		"super-admin with no team": {UserID: "admin", IsSuperAdmin: true},
	} {
		t.Run(name, func(t *testing.T) {
			bearer, _, err := s.signer.IssueAccess(id)
			if err != nil {
				t.Fatal(err)
			}
			if id.IsSuperAdmin {
				verified, err := s.signer.Verify(bearer)
				if err != nil {
					t.Fatal(err)
				}
				standing, refusal, err := s.revokeSuperAdminClaim(context.Background(), verified)
				if err != nil || refusal != nil || !standing.IsSuperAdmin {
					t.Fatalf("super-admin claim of %q does not stand (identity %+v, refusal %v, err %v): the subtest would run as a plain user", id.UserID, standing, refusal, err)
				}
			}
			w := serveNotice(s, "GET", maintenanceNoticePath, bearer, "")
			if w.Code != http.StatusOK {
				t.Fatalf("team-less GET = %d %s, want 200", w.Code, w.Body.String())
			}
			var got maintenanceNotice
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode %s: %v", w.Body.String(), err)
			}
			if !got.FenceLaunches || got.Reason != "v8 migration window" {
				t.Fatalf("team-less notice = %s, want the armed fence with its reason", w.Body.String())
			}
		})
	}
}

// Disarmed, the notice is the flag alone: a lifted fence's reason is the
// operator's record, not a banner.
func TestMaintenanceNoticeDisarmed(t *testing.T) {
	for name, put := range map[string]*platformcfg.Maintenance{
		"never armed": nil,
		"lifted":      {FenceLaunches: false, Reason: "migration done", UpdatedBy: "operator-id"},
	} {
		t.Run(name, func(t *testing.T) {
			st := platformcfg.NewMemoryStore[platformcfg.Maintenance]()
			if put != nil {
				if err := st.Put(context.Background(), *put); err != nil {
					t.Fatal(err)
				}
			}
			s, member := noticeServer(t, st)
			w := serveNotice(s, "GET", maintenanceNoticePath, member, "")
			if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"fence_launches":false}` {
				t.Fatalf("disarmed GET = %d %s", w.Code, w.Body.String())
			}
		})
	}
}

// The notice is for signed-in users only, an X-Iterion-Team header naming a
// team the caller has no standing in is refused, and it is read-only: a
// member can neither write it here nor through the admin route.
func TestMaintenanceNoticeAuthorization(t *testing.T) {
	st := platformcfg.NewMemoryStore[platformcfg.Maintenance]()
	s, member := noticeServer(t, st)

	if w := serveNotice(s, "GET", maintenanceNoticePath, "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous GET = %d %s, want 401", w.Code, w.Body.String())
	}
	foreign := httptest.NewRequest("GET", maintenanceNoticePath, nil)
	foreign.Header.Set("Authorization", "Bearer "+member)
	foreign.Header.Set(tenantScopeHeader, "someone-elses-team")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, foreign)
	if w.Code != http.StatusForbidden {
		t.Fatalf("GET scoped by X-Iterion-Team to a foreign team = %d %s, want 403", w.Code, w.Body.String())
	}
	arm := `{"fence_launches":true,"reason":"member arming"}`
	if w := serveNotice(s, "PUT", maintenanceNoticePath, member, arm); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("member PUT on the notice = %d %s, want 405", w.Code, w.Body.String())
	}
	if w := serveNotice(s, "PUT", "/api/admin/settings/maintenance", member, arm); w.Code != http.StatusForbidden {
		t.Fatalf("member PUT on the admin route = %d %s, want 403", w.Code, w.Body.String())
	}
	rec, err := st.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rec != nil {
		t.Fatalf("a member's PUT reached the store: %+v", rec)
	}
}

// A record that cannot be read is a 503, as at admission — never a
// disarmed answer that would hide the banner while launches are refused.
func TestMaintenanceNoticeReadFailure(t *testing.T) {
	s, member := noticeServer(t, brokenMaintenanceStore{})
	w := serveNotice(s, "GET", maintenanceNoticePath, member, "")
	if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "fence_launches\":false") {
		t.Fatalf("unreadable GET = %d %s, want 503", w.Code, w.Body.String())
	}
}

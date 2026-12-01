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

func serveNotice(s *Server, method, path, bearer, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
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

	w := serveNotice(s, "GET", "/api/server/maintenance", member, "")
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
			w := serveNotice(s, "GET", "/api/server/maintenance", member, "")
			if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"fence_launches":false}` {
				t.Fatalf("disarmed GET = %d %s", w.Code, w.Body.String())
			}
		})
	}
}

// The notice is for signed-in users only, and is read-only: a member can
// neither write it here nor through the admin route.
func TestMaintenanceNoticeAuthorization(t *testing.T) {
	st := platformcfg.NewMemoryStore[platformcfg.Maintenance]()
	s, member := noticeServer(t, st)

	if w := serveNotice(s, "GET", "/api/server/maintenance", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous GET = %d %s, want 401", w.Code, w.Body.String())
	}
	arm := `{"fence_launches":true,"reason":"member arming"}`
	if w := serveNotice(s, "PUT", "/api/server/maintenance", member, arm); w.Code != http.StatusMethodNotAllowed {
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
	w := serveNotice(s, "GET", "/api/server/maintenance", member, "")
	if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "fence_launches\":false") {
		t.Fatalf("unreadable GET = %d %s, want 503", w.Code, w.Body.String())
	}
}

package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/audit"
)

func TestTeamAuditResourceFilter(t *testing.T) {
	s := newOrgTestServer(t)
	s.auditStore = audit.NewMemoryStore()
	seedTeam(t, s, "t1", "acme")
	for i, target := range []string{"a", "b", "a", "b"} {
		if err := s.auditStore.Insert(context.Background(), audit.Event{
			ID: string(rune('0' + i)), Scope: audit.ScopeTenant, TenantID: "t1",
			Target: "forge_integration", TargetID: target, Action: "updated", CreatedAt: time.Unix(int64(i), 0),
		}); err != nil {
			t.Fatal(err)
		}
	}
	w := httptest.NewRecorder()
	s.handleTeamAudit(w, orgReq(superAdminCtx(), "GET", "/api/teams/t1/audit?target=forge_integration&target_id=a&limit=1&offset=1", "", "t1"))
	if w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
	var got auditListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Events) != 1 || got.Events[0].ID != "0" || got.NextOffset != 2 {
		t.Fatalf("filtered page = %+v", got)
	}
}

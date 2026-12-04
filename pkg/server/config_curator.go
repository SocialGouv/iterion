package server

import (
	"errors"
	"net/http"
	"strings"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/identity"
)

// allowCuratorRequest bounds the new configuration-only capability even on
// APIs whose ordinary operator handlers do not carry a team-role gate.
// This is an upper bound, not a grant: allowed paths still run their own checks.
func (s *Server) allowCuratorRequest(w http.ResponseWriter, r *http.Request, id auth.Identity) bool {
	if id.IsSuperAdmin || id.IsSynthetic() || s.authStore() == nil {
		return true
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if strings.HasPrefix(r.URL.Path, "/api/auth/") {
		return true
	}
	if len(parts) >= 5 && parts[0] == "api" && parts[1] == "teams" && parts[3] == "config-editor" && parts[4] == "shares" {
		return true
	}
	// Account credentials keep their existing derivation and ownership gates.
	// In particular, do not insert an unrelated team read before PAT minting.
	if len(parts) >= 3 && parts[0] == "api" && parts[1] == "me" {
		switch parts[2] {
		case "tokens", "password", "email", "sessions", "sso", "maintenance":
			return true
		}
	}
	teamID := id.TeamID
	if len(parts) >= 3 && parts[0] == "api" && parts[1] == "teams" {
		teamID = parts[2]
	}
	role := id.Role
	if teamID != "" {
		mb, err := s.authStore().GetMembership(r.Context(), id.UserID, teamID)
		if err == nil {
			role = mb.Role
		} else if !errors.Is(err, identity.ErrNotFound) {
			httpError(w, http.StatusInternalServerError, "cannot resolve configuration access")
			return false
		}
	}
	// An independent organization-admin grant still confers operator rights.
	if role == identity.RoleConfigCurator && s.orgAdminOfTeam(r.Context(), id, teamID) {
		return true
	}
	if role != identity.RoleConfigCurator {
		return true
	}
	httpError(w, http.StatusForbidden, "configuration-only access: use the shared configuration workspace")
	return false
}

package server

import (
	"errors"
	"net/http"
	"time"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/identity"
)

// requestMyEmailChangeReq is the body of POST /api/me/email.
type requestMyEmailChangeReq struct {
	NewEmail        string `json:"new_email"`
	CurrentPassword string `json:"current_password"`
}

// emailChangePendingResponse answers POST /api/me/email: the address the
// confirmation link was sent to and the link's deadline (RFC 3339).
type emailChangePendingResponse struct {
	PendingEmail string `json:"pending_email"`
	ExpiresAt    string `json:"expires_at"`
}

// confirmEmailChangeReq is the body of POST /api/auth/email/confirm.
type confirmEmailChangeReq struct {
	Token string `json:"token"`
}

// emailChangedResponse answers POST /api/auth/email/confirm: the account's
// new address.
type emailChangedResponse struct {
	Email string `json:"email"`
}

// handleRequestMyEmailChange asks for the caller's account to move to a new
// address: the current password proves the request, a one-shot link sent to
// the new address proves it (POST /api/auth/email/confirm). A personal
// access token never reaches it (refusePATProof: the request moves the
// account's sign-in identifier and recovery channel, the act of a signed-in
// owner). A wrong password is audited as a refused sign-in proof.
func (s *Server) handleRequestMyEmailChange(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	var req requestMyEmailChangeReq
	if err := readJSON(r, &req); err != nil || req.NewEmail == "" || req.CurrentPassword == "" {
		httpError(w, http.StatusBadRequest, "new_email + current_password required")
		return
	}
	pending, err := s.authSvc.RequestEmailChange(r.Context(), id.UserID, req.CurrentPassword, req.NewEmail)
	if err != nil {
		if errors.Is(err, auth.ErrInvalidCredentials) {
			s.auditLoginFailed(r, loginAttempt{method: loginMethodPassword, flow: loginFlowEmailChange, account: id.UserID}, err)
		}
		s.emailChangeError(w, r, err)
		return
	}
	writeJSONStatus(w, http.StatusAccepted, emailChangePendingResponse{
		PendingEmail: pending.Email,
		ExpiresAt:    pending.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

// handleConfirmEmailChange redeems the link POST /api/me/email sent: the
// account moves to the address the link reached. Public — the link is the
// credential — and throttled like a sign-in. It opens no session: a signed-in
// client re-reads GET /api/auth/me.
func (s *Server) handleConfirmEmailChange(w http.ResponseWriter, r *http.Request) {
	if s.authSvc == nil {
		httpError(w, http.StatusServiceUnavailable, "auth not configured")
		return
	}
	var req confirmEmailChangeReq
	if err := readJSON(r, &req); err != nil || req.Token == "" {
		httpError(w, http.StatusBadRequest, "token required")
		return
	}
	res, err := s.authSvc.ConfirmEmailChange(r.Context(), req.Token)
	if err != nil {
		s.emailChangeError(w, r, err)
		return
	}
	meta := map[string]any{
		"email":          res.User.Email,
		"previous_email": res.PreviousEmail,
		"by":             "owner",
	}
	withPersonalSpaceRename(meta, res.PersonalSpaceRenamed, res.PersonalSpaceErr)
	s.auditPlatform(r, "", "user.email_changed", "user", res.User.ID, meta)
	writeJSON(w, emailChangedResponse{Email: res.User.Email})
}

// withPersonalSpaceRename adds to a user.email_changed audit line what moved
// with the address in the account's personal organization and team
// (auth.Service.FollowAddressInPersonalSpace), and what kept it from moving:
// a failure there does not undo the change, so the trail is where it shows.
func withPersonalSpaceRename(meta map[string]any, renamed []string, err error) {
	if len(renamed) > 0 {
		meta["personal_space_renamed"] = renamed
	}
	if err != nil {
		meta["personal_space_error"] = err.Error()
	}
}

// emailChangeError answers a refused or failed address change: the status
// mapAuthErrorStatus gives it, with the typed code emailChangeCode names
// when it has one; anything else goes to authError (a wrong current
// password is 401, a store failure 500).
func (s *Server) emailChangeError(w http.ResponseWriter, r *http.Request, err error) {
	code := emailChangeCode(err)
	if code == "" {
		s.authError(w, r, err)
		return
	}
	s.httpErrorCode(w, r, mapAuthErrorStatus(err), code, "%s", err.Error())
}

// emailChangeCode is the error_code of an address-change refusal, the one
// the studio reads, and "" for anything else.
func emailChangeCode(err error) string {
	switch {
	case errors.Is(err, identity.ErrInvalidEmail), errors.Is(err, identity.ErrReservedEmail):
		return "invalid_email"
	case errors.Is(err, auth.ErrEmailUnchanged):
		return "email_unchanged"
	case errors.Is(err, auth.ErrEmailChangeLinkInvalid):
		return "email_change_link_invalid"
	case errors.Is(err, identity.ErrEmailAlreadyTaken):
		return "email_taken"
	case errors.Is(err, identity.ErrUserEmailChanged):
		return "email_changed_meanwhile"
	case errors.Is(err, auth.ErrPasswordRequired):
		return "password_required"
	case errors.Is(err, auth.ErrEmailDeliveryUnavailable):
		return "email_delivery_unavailable"
	case errors.Is(err, auth.ErrEmailDeclaredByOperator):
		return "email_declared_by_operator"
	}
	return ""
}

// refusePATProof answers 403 to a personal access token before next — and
// before the current-password limiter wrapped inside it: a token that may
// never pass the route must not spend the account's proof bucket, which the
// owner's own session shares (keyed on the account).
func refusePATProof(what string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if id, _ := auth.FromContext(r.Context()); id.Credential == auth.CredentialPAT {
			httpError(w, http.StatusForbidden, "a personal access token cannot change the account %s: sign in to change it", what)
			return
		}
		next(w, r)
	}
}

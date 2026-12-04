package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/dispatcher/tracker"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
)

// The run-by-id choke point (ADR-103): a route that addresses a run by id is
// served from the RUN's team, whatever team the credential is pinned to. The
// caller's standing IN that team authorizes — read for a viewer, actions for
// a member; a run the caller cannot see answers 404 exactly like a missing
// one. Run identifiers and their existence are not secrets (ADR-103);
// authorization protects contents and actions.
//
// Classification is by the ROUTE THE MUX MATCHES (the pattern), never by raw
// path prefixes: a future static sibling of /api/runs/{id} (say a new
// "GET /api/runs/stats") contains no {id} wildcard and stays outside the
// class by construction. The class test walks the mux and pins every route
// of the class to this choke point.

// runScopePrefix is one canonical run pattern shape: the fixed segment
// chain that precedes the id wildcard and the wildcard's index.
type runScopePrefix = struct {
	fixedSegments int
	segments      []string
}

// runScopePrefixes are the fixed segment chains that precede the id
// wildcard in the four canonical run patterns ("api/runs" = 2 fixed
// segments before the id, "api/ws/runs" = 3). The wildcard's NAME is
// irrelevant: any registered wildcard at that position puts the route in
// the class, so a future `{runID}` spelling cannot silently fall outside
// it (the review's M1 — the hole F1 closed, reopened by a rename). The
// CHAIN, though, must match exactly — a wildcard at the same index under
// /api/teams is another resource, not a run.
var runScopePrefixes = []runScopePrefix{
	{2, []string{"api", "runs"}},
	{3, []string{"api", "ws", "runs"}},
}

// runScopeLadderRoutes names the GET routes that are ACTIONS despite their
// method: the CDP pump hands the caller the run's browser (navigate, run
// JS, read the page), the shell hands its terminal. A viewer reads the
// run; these take a member. Keyed by the fixed segment chain after the id.
var runScopeLadderRoutes = map[string]bool{
	"browser/cdp": true,
	"shell":       true,
}

// issueScopePrefixes are the fixed segment chains that precede the id
// wildcard of the BOARD issue routes (ADR-141): the native REST family and
// the pipeline-board family — the forge per-card routes ride the native
// chain. Classified only when the issue-tenant resolver capability exists
// (cloud): self-hosted's single store has no tenancy to decouple.
var issueScopePrefixes = []runScopePrefix{
	{4, []string{"api", "v1", "native", "issues"}},
	{4, []string{"api", "v1", "pipeline-board", "tasks"}},
}

// ErrAmbiguousIssueID marks an issue id PREFIX that names more than one
// issue across teams: an ambiguous prefix is not an address, so the
// ambient stamp decides and the handler's own resolution renders the
// verdict for the caller's team.
var ErrAmbiguousIssueID = errors.New("ambiguous issue id prefix")

// issueIDClass is the board twin of runIDClass (ADR-141).
func (s *Server) issueIDClass(r *http.Request) (string, bool, int) {
	if s == nil || s.mux == nil || s.cfg.IssueTenantResolver == nil {
		return "", false, 0
	}
	_, pattern := s.mux.Handler(r)
	if pattern == "" {
		return "", false, 0
	}
	for _, w := range issueScopePrefixes {
		if !patternWildcardAt(pattern, w) {
			continue
		}
		return extractRunID(r.URL.EscapedPath(), w.fixedSegments), true, w.fixedSegments
	}
	return "", false, 0
}

// routeSubPath returns the request path segments AFTER the id wildcard
// position, unescaped, for a route classified under the given prefix.
func routeSubPath(path string, fixedSegments int) []string {
	escaped := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(escaped) <= fixedSegments+1 {
		return nil
	}
	out := make([]string, 0, len(escaped)-fixedSegments-1)
	for _, seg := range escaped[fixedSegments+1:] {
		seg, err := url.PathUnescape(seg)
		if err != nil {
			return nil
		}
		out = append(out, seg)
	}
	return out
}

// extractRunID reads the {id} path value the way ServeMux would resolve it:
// the escaped path is split on "/" FIRST, then each segment is unescaped, so
// a caller-supplied id holding an escaped slash ("a%2Fb") stays one segment
// and agrees with r.PathValue("id") at the handler.
func extractRunID(path string, fixedSegments int) string {
	if !strings.HasPrefix(path, "/") {
		return ""
	}
	escaped := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(escaped) <= fixedSegments {
		return ""
	}
	id, err := url.PathUnescape(escaped[fixedSegments])
	if err != nil {
		return ""
	}
	return id
}

// patternWildcardAt reports whether a registered pattern is shaped like a
// run-addressed route: the pattern's path carries the prefix chain
// ("api/runs" or "api/ws/runs") AND a wildcard — any {name} spelling — at
// the id position. The chain must match EXACTLY: /api/teams/{id} has a
// wildcard at the same index and must stay OUT of the class.
func patternWildcardAt(pattern string, w runScopePrefix) bool {
	p := pattern
	if i := strings.Index(p, " "); i >= 0 && !strings.HasPrefix(p, "/") {
		p = p[i+1:]
	}
	segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
	if len(segs) <= w.fixedSegments {
		return false
	}
	for j, want := range w.segments {
		if segs[j] != want {
			return false
		}
	}
	seg := segs[w.fixedSegments]
	return strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}")
}

// runIDClass reports the run id a request addresses by route pattern, and
// whether the request is in the class at all. The pattern comes from the mux
// itself (the same lookup the Sentry transaction naming uses), so the class
// is the set of REGISTERED routes with an id wildcard under /api/runs and
// /api/ws/runs — fixed siblings are structurally excluded.
func (s *Server) runIDClass(r *http.Request) (string, bool, int) {
	if s == nil || s.mux == nil {
		return "", false, 0
	}
	_, pattern := s.mux.Handler(r)
	if pattern == "" {
		return "", false, 0
	}
	for _, w := range runScopePrefixes {
		if !patternWildcardAt(pattern, w) {
			continue
		}
		return extractRunID(r.URL.EscapedPath(), w.fixedSegments), true, w.fixedSegments
	}
	return "", false, 0
}

// runTenant resolves the team that owns a run, team-blind, LIVE on every
// request: the same indexed read is the existence check the 404 contract
// needs, so a run deleted here or on another replica stops resolving
// immediately (the review's R3d92d8 - a tenant cache would serve deleted
// runs from sub-routes that never load the parent). The caller's own
// tenant stamp must not filter the lookup: store.TeamBlind clears it AND
// lifts the fail-closed guard - a detached context alone would keep the
// stamp and the query would only see the caller's team.
func (s *Server) runTenant(ctx context.Context, runID string) (string, error) {
	run, err := s.runs.LoadRunCtx(store.TeamBlind(ctx), runID)
	if err != nil {
		return "", err
	}
	return run.TenantID, nil
}

// identityInTeam is the ONE computation of a caller's standing in a team
// (ADR-103): it both authorizes and produces the effective identity handlers
// see — TeamID = the run's team, Role = the caller's role THERE, org lineage
// resolved for that team. Precedence:
//
//   - synthetic principals never pass (they speak for a share or a webhook,
//     not for a person);
//   - a super-admin keeps full power, re-anchored on the run's team;
//   - a direct membership gives its role (a config_editor membership is not
//     a viewer — ADR-078 — and sees no runs);
//   - an org admin/owner of the team's parent org reads as a viewer, marked
//     Via: this GRANTS what the pinned-token path refused before (an org
//     admin's PAT pinned to another team was unusable there), it does not
//     widen a session beyond canViewTeam;
//   - a plain org member of the team's parent org reads as a viewer too,
//     but only when the team's run-visibility axis (ADR-148) is explicitly
//     opened to the org — a per-team flag the org sets, marked Via:
//     org-shared; every action stays behind the member rung;
//   - everyone else: not authorized.
//
// The axis is a BY-ID grant: allowOrgShared marks the callers that sit on
// the run-addressed/WS-scope paths, where the grant was decided. The
// X-Iterion-Team header re-scope passes false — the header costs exactly
// what a team switch would demand, and a plain org member's switch into
// the team is refused; letting the axis ride the header would open the
// team's run LISTS and stats to it (the ADR-148 review's R1141b0).
//
// A membership-store FAILURE is an error, never a silent degrade to viewer.
func (s *Server) identityInTeam(ctx context.Context, id auth.Identity, teamID string, allowOrgShared bool) (auth.Identity, bool, error) {
	return identityInTeamOn(s.authStore(), ctx, id, teamID, allowOrgShared)
}

// identityInTeamOn is identityInTeam against an explicit identity store —
// the same computation, testable against stubbed membership failures.
// allowOrgShared carries the by-id contract line: true on the
// run-addressed and WS-standing paths, false on the header re-scope.
func identityInTeamOn(st identity.Store, ctx context.Context, id auth.Identity, teamID string, allowOrgShared bool) (auth.Identity, bool, error) {
	if id.IsSynthetic() {
		return auth.Identity{}, false, nil
	}
	// The re-scope is the second address of a team: a credential pinned to
	// one team reaches no run and no issue of another, whatever standing its
	// owner holds there. "Not authorized" here, so the caller answers the
	// 404 a run they cannot see answers — no existence oracle over the
	// teams the pin excludes.
	if id.PinRefusesTeam(teamID) {
		return auth.Identity{}, false, nil
	}
	if id.IsSuperAdmin {
		return withCredentialOf(auth.Identity{
			UserID: id.UserID, Email: id.Email, IsSuperAdmin: true,
			OrgID: id.OrgID, OrgRole: id.OrgRole,
			TeamID: teamID, Role: identity.RoleAdmin,
			Via: "super-admin",
		}, id), true, nil
	}
	mb, err := st.GetMembership(ctx, id.UserID, teamID)
	curator := err == nil && mb.Role == identity.RoleConfigCurator
	switch {
	case err == nil && !curator:
		if !mb.Role.AtLeast(identity.RoleViewer) {
			// A config_editor (rank 0) or empty role is not a rung:
			// ADR-078 keeps the capability out of the run console.
			return auth.Identity{}, false, nil
		}
		effective := withCredentialOf(auth.Identity{
			UserID: id.UserID, Email: id.Email,
			OrgID: id.OrgID, OrgRole: id.OrgRole,
			TeamID: teamID, Role: mb.Role,
			Via: "membership",
		}, id)
		// The run's team's ORG is the organization this request acts in:
		// a member resuming a run of another org must be gated —
		// suspension, monthly budgets — by THAT org, not the
		// credential's (the review's Reba7e7). Same-org runs, the
		// overwhelming case, keep the credential's context with no
		// extra read; a cross-org run resolves the caller's standing in
		// the run's org, and a lookup that FAILS propagates.
		if t, terr := st.GetTeam(ctx, teamID); terr == nil && t.OrgID != "" && t.OrgID != id.OrgID {
			om, oerr := st.GetOrgMembership(ctx, id.UserID, t.OrgID)
			if oerr != nil && !errors.Is(oerr, identity.ErrNotFound) {
				return auth.Identity{}, false, oerr
			}
			effective.OrgID = t.OrgID
			if oerr == nil {
				effective.OrgRole = om.Role
			}
		}
		return effective, true, nil
	case errors.Is(err, identity.ErrNotFound) || curator:
		// No ladder membership. A curator retains independent org-admin
		// lineage as a viewer, but cannot take the org-shared member path.
		// ONE pass over
		// the store: team → org, then the caller's org membership — no
		// delegation to orgAdminOfTeam, which would read the same rows
		// twice (the review's F3). A read that FAILS — as opposed to
		// answering "absent" — propagates: an outage is never a refusal
		// dressed as one (the review's M2).
		t, terr := st.GetTeam(ctx, teamID)
		if terr != nil && !errors.Is(terr, identity.ErrNotFound) {
			return auth.Identity{}, false, terr
		}
		if terr != nil || t.OrgID == "" {
			return auth.Identity{}, false, nil
		}
		om, oerr := st.GetOrgMembership(ctx, id.UserID, t.OrgID)
		if oerr != nil && !errors.Is(oerr, identity.ErrNotFound) {
			return auth.Identity{}, false, oerr
		}
		if oerr != nil || !om.Role.Valid() {
			return auth.Identity{}, false, nil
		}
		// The org reach, narrowest grant first: an org admin/owner reads
		// as a viewer on every team of their org (what canViewTeam would
		// grant); a plain org member does too, but ONLY on a team whose
		// run-visibility axis (ADR-148) is explicitly opened to the org —
		// a per-team, org-gated flag read LIVE with the team above. Both
		// land as a viewer: the ladder still refuses every action, and
		// cdp/shell stay member-only.
		via := ""
		switch {
		case om.Role.AtLeast(identity.OrgRoleAdmin):
			via = "org-admin-lineage"
		case allowOrgShared && !curator && t.RunVisibility == identity.RunVisibilityOrg:
			via = "org-shared"
		default:
			return auth.Identity{}, false, nil
		}
		return withCredentialOf(auth.Identity{
			UserID: id.UserID, Email: id.Email,
			OrgID: t.OrgID, OrgRole: om.Role,
			TeamID: teamID, Role: identity.RoleViewer,
			Via: via,
		}, id), true, nil
	default:
		// A transient store failure must NOT degrade into a verdict.
		return auth.Identity{}, false, err
	}
}

// withCredentialOf returns scoped carrying the credential facts of from — the
// principal kind, the token id, the credential kind, its expiry, its session
// and its team pin — so an identity re-scoped to a run's team is still the
// credential that was presented: what it may mint, until when, and which team
// it is bound to do not change with the team it acts in.
func withCredentialOf(scoped, from auth.Identity) auth.Identity {
	scoped.Kind = from.Kind
	scoped.JTI = from.JTI
	scoped.Credential = from.Credential
	scoped.ExpiresAt = from.ExpiresAt
	scoped.SessionLineage = from.SessionLineage
	scoped.SessionGeneration = from.SessionGeneration
	scoped.CredentialID = from.CredentialID
	scoped.MintedBy = from.MintedBy
	scoped.TeamPin = from.TeamPin
	scoped.OrgPin = from.OrgPin
	return scoped
}

// runScopeLadder is the route ladder of ADR-103, enforced HERE at the choke
// point rather than per handler: reads (GET/HEAD, the WebSocket upgrades
// included) take a viewer; every action a route performs on the run
// (cancel, resume, rewind, answer, upload, delete) takes a member. A viewer
// of the team is exactly that — read-only (#1847); a config_editor sees no
// runs at all (ADR-078). Super-admins carry RoleAdmin through
// identityInTeam and pass both rungs. GET routes that hand the caller a
// LIVE CONTROL of the run — the CDP pump (navigate, run JS, read the page)
// and the shell terminal — are actions despite their method and take a
// member too (the review's H2).
func (s *Server) runScopeLadder(r *http.Request, fixedSegments int, role identity.Role) bool {
	isRead := r.Method == http.MethodGet || r.Method == http.MethodHead
	if isRead {
		// A GET that hands the caller live control of the run is an
		// action: the CDP pump (navigate, run JS, read the page) and the
		// shell terminal take a member, not a viewer.
		joined := strings.Join(routeSubPath(r.URL.EscapedPath(), fixedSegments), "/")
		for route := range runScopeLadderRoutes {
			if joined == route || strings.HasPrefix(joined, route+"/") {
				isRead = false
				break
			}
		}
	}
	if isRead {
		return role.AtLeast(identity.RoleViewer)
	}
	return role.AtLeast(identity.RoleMember)
}

// scopeRunByID is the choke point the auth middleware calls INSTEAD OF
// stampAuthedContext on every authenticated request. Routes that address a
// run by id are resolved to the RUN's team and stamped with the caller's
// standing THERE; every other route stamps exactly as before (the original
// identity, the original team). ok=false means the response is already
// written: 404 for a run that does not exist, that the caller cannot see or
// whose stored tenant is invalid (one answer, no existence oracle), 403 for a
// caller without the ladder's rung, 500 when the store fails (fail visibly,
// never a degrade).
func (s *Server) scopeRunByID(w http.ResponseWriter, r *http.Request, id auth.Identity) (context.Context, bool) {
	if issueID, isIssue, fixedSegments := s.issueIDClass(r); isIssue {
		return s.scopeIssueByID(w, r, id, issueID, fixedSegments)
	}
	runID, ok, fixedSegments := s.runIDClass(r)
	if !ok {
		return s.stampAuthedContext(w, r, id)
	}
	if runID == "" {
		// A matched wildcard with nothing in it (a double slash the mux
		// would have redirected): nothing to resolve — 404, not a store
		// error with an empty id.
		s.httpErrorFor(w, r, http.StatusNotFound, "run not found")
		return nil, false
	}
	team, err := s.runTenant(r.Context(), runID)
	if err != nil {
		if errors.Is(err, store.ErrRunNotFound) || errors.Is(err, store.ErrRunDeleted) {
			s.httpErrorFor(w, r, http.StatusNotFound, "run not found: %v", err)
			return nil, false
		}
		if errors.Is(err, store.ErrInvalidRunDataIdentity) {
			// A run document whose tenant the strict rule refuses has no
			// team anyone can stand in: it answers the 404 of a missing
			// run to every caller (a distinct status would be an
			// existence oracle), and the corruption is logged for the
			// operator.
			if s.logger != nil {
				s.logger.Warn("run scope: run %s refused, its stored tenant is invalid: %v", runID, err)
			}
			s.httpErrorFor(w, r, http.StatusNotFound, "run not found: %s", runID)
			return nil, false
		}
		s.httpErrorFor(w, r, http.StatusInternalServerError, "resolve run tenant: %v", err)
		return nil, false
	}
	resolved, ok, err := s.identityInTeam(r.Context(), id, team, true)
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "resolve standing in team %s: %v", team, err)
		return nil, false
	}
	if !ok {
		// No standing in the run's team: the run is invisible — the
		// same 404 a missing run answers (no existence oracle).
		s.httpErrorFor(w, r, http.StatusNotFound, "run not found: %s", runID)
		return nil, false
	}
	if !s.runScopeLadder(r, fixedSegments, resolved.Role) {
		// Visible, but the ladder refuses this action for the caller's
		// role (a viewer acting): a plain 403.
		s.httpErrorFor(w, r, http.StatusForbidden, "your role in team %s does not allow this action", team)
		return nil, false
	}
	// A19 (#2148): a cross-team read granted by the super-admin flag —
	// and only such a grant — crosses the named, audited predicate. A
	// membership or org-admin standing is the ordinary path and stays
	// unaudited; the flag that reaches everywhere is exactly the one
	// that must leave a trace.
	if resolved.Via == "super-admin" && id.TeamID != team {
		s.superAdminRunRead(r, id, team, "run.cross_team_read", runID, nil)
	}
	// byID: the run's team is the scope this request acts in — the
	// explicit team header must not fight the resource's team (the
	// class test pins it).
	return s.stampIdentity(w, r, resolved, true)
}

// scopeIssueByID is the board twin of the run arm (ADR-141): the issue's
// team resolves team-blind through the issue-tenant resolver, the caller's
// standing in THAT team authorizes — reads for a viewer, mutations for a
// member, the run ladder's rule (no board GET hands out live control) —
// and the stamp lands on the issue's team, so every handler's per-request
// store resolution (cloudBoardResolve reads the stamped team) serves the
// issue's own board unchanged. An issue the caller cannot see answers 404
// exactly like a missing one; a resolver that cannot read is a 500; an
// ambiguous id prefix is not an address — the ambient stamp decides.
// allowOrgShared=false: the run-visibility axis (ADR-148) is a RUNS grant —
// it does not reach the board surface.
func (s *Server) scopeIssueByID(w http.ResponseWriter, r *http.Request, id auth.Identity, issueID string, fixedSegments int) (context.Context, bool) {
	if issueID == "" {
		s.httpErrorFor(w, r, http.StatusNotFound, "issue not found")
		return nil, false
	}
	team, err := s.cfg.IssueTenantResolver(r.Context(), issueID)
	switch {
	case err == nil:
	case errors.Is(err, ErrAmbiguousIssueID):
		return s.stampAuthedContext(w, r, id)
	case errors.Is(err, tracker.ErrNotFound):
		s.httpErrorFor(w, r, http.StatusNotFound, "issue not found")
		return nil, false
	default:
		s.httpErrorFor(w, r, http.StatusInternalServerError, "resolve issue tenant: %v", err)
		return nil, false
	}
	resolved, ok, err := s.identityInTeam(r.Context(), id, team, false)
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "resolve standing in team %s: %v", team, err)
		return nil, false
	}
	if !ok {
		// No standing in the issue's team: the issue is invisible — the
		// same 404 a missing issue answers (no existence oracle).
		s.httpErrorFor(w, r, http.StatusNotFound, "issue not found")
		return nil, false
	}
	if !s.runScopeLadder(r, fixedSegments, resolved.Role) {
		s.httpErrorFor(w, r, http.StatusForbidden, "your role in team %s does not allow this action", team)
		return nil, false
	}
	if resolved.Via == "super-admin" && id.TeamID != team {
		s.superAdminRunRead(r, id, team, "issue.cross_team_read", issueID, nil)
	}
	return s.stampIdentity(w, r, resolved, true)
}

// attachRunViewer stamps the caller's effective standing for THIS run
// onto a snapshot about to be served (the ADR-148 review's F4): the
// choke point resolved it; the studio derives its action affordances
// from it instead of guessing from run status. No identity (or none
// with a role — a local, auth-less server), no field: today's
// affordances stand.
func attachRunViewer(r *http.Request, snap *runview.RunSnapshot) {
	id, _ := auth.FromContext(r.Context())
	if id.Role == "" {
		return
	}
	snap.Viewer = &runview.RunViewer{Role: string(id.Role), Via: id.Via}
}

// socketStanding is what one tick of an open run socket (the Browser-Live
// CDP bridge, the post-mortem shell) concluded about the connection it
// tends.
type socketStanding int

const (
	// socketStands: the credential stands and the scope its upgrade resolved
	// still holds. The socket keeps going.
	socketStands socketStanding = iota
	// socketCredentialRefused: the credential no longer stands — nothing it
	// sends will be served again. The socket closes naming
	// credential_refused.
	socketCredentialRefused
	// socketScopeLost: the scope the upgrade resolved no longer holds — the
	// run is gone, or the caller no longer holds a member standing in the
	// run's team. The socket closes naming scope_lost.
	socketScopeLost
	// socketUnreadable: a read did not complete — no verdict. The socket
	// stays and the caller counts the tick toward its own fail-closed limit.
	socketUnreadable
)

// socketTick is one tick's verdict plus what the caller needs to act on it.
type socketTick struct {
	outcome socketStanding
	// cause names what happened, for the close frame and the log line.
	// Empty while the socket stands.
	cause string
}

// runSocketStanding re-asks, for an open run socket, the two questions its
// upgrade answered once: does the credential still stand, and does the scope
// it resolved still hold. The scope half is the run console's own
// per-envelope computation (runConn.mutationAllowed), shared by every open
// command surface so the answer cannot diverge: the run's team, live, then
// the caller's standing in it, the super-admin reach read from the account
// as THIS tick's standing read just returned it — never from the flag the
// upgrade snapshotted.
//
// A bridge or a shell has no envelope to refuse, so a lost scope closes the
// socket instead of refusing one frame — the fail-closed rule its three-read
// counter already implements for a standing nobody could re-check. A read
// that did not complete is no verdict (socketUnreadable): the server's own
// failure is no refusal, and mapAuthErrorStatus told the two apart above.
func (s *Server) runSocketStanding(ctx context.Context, runID string, opener auth.Identity) socketTick {
	user, err := s.checkStanding(ctx, opener)
	if err != nil {
		if mapAuthErrorStatus(err) >= http.StatusInternalServerError {
			if s.logger != nil {
				s.logger.Error("server: run socket of %s: the standing of its credential could not be read: %v", runID, err)
			}
			return socketTick{outcome: socketUnreadable}
		}
		return socketTick{outcome: socketCredentialRefused, cause: err.Error()}
	}
	team, terr := s.runTenant(ctx, runID)
	if terr != nil {
		if errors.Is(terr, store.ErrRunNotFound) || errors.Is(terr, store.ErrRunDeleted) {
			return socketTick{outcome: socketScopeLost, cause: "the run this socket watches is gone"}
		}
		if s.logger != nil {
			s.logger.Error("server: run socket of %s: its team could not be resolved: %v", runID, terr)
		}
		return socketTick{outcome: socketUnreadable}
	}
	scoped := opener
	scoped.IsSuperAdmin = user.IsSuperAdmin
	resolved, ok, serr := identityInTeamOn(s.authStore(), ctx, scoped, team, true)
	if serr != nil {
		if s.logger != nil {
			s.logger.Error("server: run socket of %s: the caller's standing in %s could not be read: %v", runID, team, serr)
		}
		return socketTick{outcome: socketUnreadable}
	}
	if !ok || !resolved.Role.AtLeast(identity.RoleMember) {
		return socketTick{outcome: socketScopeLost, cause: "your standing in the run's team no longer holds"}
	}
	return socketTick{outcome: socketStands}
}

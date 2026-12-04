package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/pat"
	"github.com/SocialGouv/iterion/pkg/store"
)

// authCookieName is the HttpOnly cookie carrying the access JWT for
// the SPA. CLI / SDK clients use Authorization: Bearer <jwt>.
const authCookieName = "iterion_auth"

// refreshCookieName is the HttpOnly cookie carrying the refresh
// token. Scoped to the /api/auth path so it never leaves the auth
// endpoints (Path=/ under the __Host- prefix — see refreshCookiePath).
const refreshCookieName = "iterion_refresh"

// hostCookiePrefix makes a cookie unwritable by any host but the exact one
// that served the response: the browser only accepts it with Secure, Path=/
// and NO Domain attribute. That is what stops a sibling host under a shared
// registrable domain from tossing a same-named cookie to pin a victim onto
// its own session. Deployments that cannot satisfy those terms (a plaintext
// local studio, or an explicit CookieDomain) keep the bare names — see
// Server.usesHostPrefix.
const hostCookiePrefix = "__Host-"

// requireAuth wraps next with JWT verification. On success it
// injects the resolved Identity into the request context.
//
// Health endpoints (/healthz, /readyz) and unauthenticated /auth/*
// routes (login/register/refresh/logout) bypass this middleware via
// the public-route check in (*Server).withAuth — this function only
// runs once that gate has matched.
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A team route's {id} is the team's UUID from here on, whichever
		// spelling the caller used (#1931) — before ANY reader below (the
		// authz checks, teamPathTenantCtx, the stores) sees the raw value.
		// A no-op before routing (the authMiddleware wrap): no path values
		// are set yet, and the per-route wrap re-runs it after the mux has.
		teamResolved := s.canonicalizeTeamPathValue(r)
		if s.cfg.DisableAuth {
			// Dev mode synthesizes a super-admin identity, so the ghost
			// refusal of the authenticated path below applies unconditionally.
			if !teamResolved && isStateChangingMethod(r.Method) {
				ghostTeamMutatingRefusal(w, r)
				return
			}
			// Dev mode: synthesize a super-admin identity so handlers
			// behave as if the request was authenticated. Never use
			// in production. Stamp a stable "dev" tenant_id/user_id
			// onto the store-level ctx so the mongo store's fail-
			// closed tenant guard accepts writes (otherwise SaveRun
			// panics on cross-tenant queries). Filesystem store
			// ignores the tag; mongo scopes the dev-mode data under
			// one synthetic tenant — fine for local + cloud-e2e use.
			ctx := auth.WithIdentity(r.Context(), auth.Identity{
				UserID:       "dev",
				Email:        "dev@local",
				IsSuperAdmin: true,
				Credential:   auth.CredentialDevMode,
			})
			ctx = store.WithIdentity(ctx, "dev", "dev")
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		// Single-use WS ticket path (?ticket= on a WS-upgrade path): the
		// ticket resolves DIRECTLY to an identity, so it runs before the
		// JWT/PAT verification. A presented ticket is never a fall-through
		// to the (absent) bearer: one that authenticates nobody is a 401,
		// and a redemption the store could not complete answers through
		// identityFailure (500, the generic body, the cause logged) — the
		// ticket may still be live, so a 401 would misstate it.
		if id, presented, err := s.wsTicketIdentity(r); presented {
			if errors.Is(err, errWSTicketRefused) {
				httpError(w, http.StatusUnauthorized, "%s", err.Error())
				return
			}
			if err != nil {
				s.identityFailure(w, r, err)
				return
			}
			// The run-by-id choke point (ADR-103): a ticket whose WS
			// route addresses a run by id is re-scoped to the RUN's team
			// exactly like any other credential.
			ctx, ok := s.scopeRunByID(w, r, id)
			if !ok {
				return
			}
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		token := s.extractBearer(r)
		if token == "" {
			httpError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		var id auth.Identity
		if strings.HasPrefix(token, pat.TokenPrefix) {
			// Personal access token path (programmatic clients). The
			// prefix branch keeps the JWT hot path allocation-free.
			// Fail-closed: an iap_ bearer with no PAT store is a 401,
			// never a fall-through to JWT parsing.
			var err error
			id, err = s.identityFromPAT(r.Context(), token)
			if err != nil {
				// A row the server could not READ is its own failure, not a
				// verdict on the credential: it answers through
				// identityFailure (500, the generic body, the cause logged)
				// like every other identity route. Only a refusal is a 401.
				var failure patIdentityFailure
				if errors.As(err, &failure) {
					s.identityFailure(w, r, fmt.Errorf("resolve the identity of a personal access token: %w", failure.err))
					return
				}
				httpError(w, http.StatusUnauthorized, "%s", err.Error())
				return
			}
		} else {
			if s.signer == nil {
				httpError(w, http.StatusInternalServerError, "auth not configured")
				return
			}
			var err error
			id, err = s.signer.Verify(token)
			if err != nil {
				switch {
				case errors.Is(err, auth.ErrTokenExpired):
					httpError(w, http.StatusUnauthorized, "token expired")
				default:
					httpError(w, http.StatusUnauthorized, "token invalid")
				}
				return
			}
			// The super-admin claim is re-derived HERE, where the identity is
			// established (revokeSuperAdminClaim): the flag a JWT carries was
			// minted with it and says nothing about the account now. Every
			// reader below — the platform-admin routes, the team/org RBAC
			// escape hatches, the org-member placement, the marketplace
			// moderation, the global memory space, the cross-account PAT
			// revoke, the org-SSO proof bypass — reads a flag that stands.
			// A token that claims nothing pays nothing.
			if id.IsSuperAdmin && id.Credential == auth.CredentialAccessToken {
				var refusal error
				id, refusal, err = s.revokeSuperAdminClaim(r.Context(), id)
				if err != nil {
					s.identityFailure(w, r, fmt.Errorf("check the platform authority of %s: %w", id.UserID, err))
					return
				}
				if refusal != nil {
					r = r.WithContext(withSuperAdminRefusal(r.Context(), refusal))
				}
			}
		}
		// Stamp both the auth identity (for handlers + RBAC checks)
		// and the store-level tenant_id / user_id (for the Mongo
		// query filters in pkg/store/mongo). The store layer keeps
		// its own keys so it can stay independent of pkg/auth.
		// scopeRunByID is the run-by-id choke point (ADR-103): routes
		// addressing a run by id are stamped with the caller's standing
		// in the RUN's team; everything else stamps as before.
		ctx, ok := s.scopeRunByID(w, r, id)
		if !ok {
			return
		}
		// The canManageTeam probe stays behind the short-circuit: it costs
		// a store read, due only on a request already known to name a ghost
		// team with a mutating method — never on the hot path.
		if !teamResolved && isStateChangingMethod(r.Method) && s.canManageTeam(ctx, id, r.PathValue("id")) {
			ghostTeamMutatingRefusal(w, r)
			return
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// ghostTeamMutatingRefusal writes the #2046 refusal — 404 naming the
// unknown spelling — for a MUTATING /api/teams/{id}/… route whose {id}
// resolves to NO team (canonicalizeTeamPathValue left the ghost spelling
// in place) and whose caller's authz would otherwise PASS: canManageTeam
// admits a super-admin over any spelling, so without this refusal a
// mutating call keyed its rows by the ghost — a store split invisible to
// every UUID reader (a case-variant TEAM-A next to team-a).
//
// The callers gate it on canManageTeam rather than refusing everyone:
// anyone the ghost's authz already rejects keeps their handler's 403, so
// the 404 is no existence oracle over team spellings (the rule
// handlePutOrgMember states for its own 404/200 split). Read routes never
// come here — they keep the ghost semantics #1931 preserved deliberately.
//
// Accepted residual: GET /api/teams/{id}/forge/connections/{conn_id}/health
// is a READ route (never refused here) whose syncGrantedPermissions can
// still UPDATE a legacy pre-#2046 row already keyed by a ghost spelling —
// in place, under the same tenant. It creates no new split, so it is left
// as is; new ghost-keyed rows are what this refusal exists to prevent.
func ghostTeamMutatingRefusal(w http.ResponseWriter, r *http.Request) {
	httpError(w, http.StatusNotFound,
		"unknown team %q — no team has this id or slug; the mutating call was refused rather than keyed by a spelling no reader resolves", r.PathValue("id"))
}

// tenantFreePrefixes lists the routes an authenticated but TEAM-LESS
// identity may still reach: the account/tenancy surfaces needed to GET
// an active team (profile, sessions, switch-team — which mints a
// teamful JWT — under /api/auth/), org bootstrap (/api/orgs), and the
// super-admin surfaces (/api/admin/), which query the store under
// WithoutTenantFilter by design (non-admins are 403'd by
// requireSuperAdmin regardless). Everything else is tenant-scoped:
// letting a team-less ctx through used to reach the Mongo store's
// fail-closed tenant guard as a recovered PANIC on every request — a
// silent 500 for the caller and pure noise burying real crashes
// (Sentry ITERION-13/-1W/-1Z, 1800+ events). The rejection below is
// explicit and actionable instead; the store guard stays as the
// last-resort backstop.
//   - /api/auth/  : profile, sessions, switch-team (mints a teamful JWT)
//   - /api/me     : USER-scoped resources (oauth connections, sso links —
//     their handlers key on id.UserID, never the tenant)
//   - /api/orgs   : org bootstrap/listing
//   - /api/teams/ : team administration scoped by the PATH's team id —
//     the handlers resolve membership and stamp the target
//     team themselves; the caller's ACTIVE team is
//     irrelevant there by design
//   - /api/admin/ : super-admin surfaces (WithoutTenantFilter by design;
//     non-admins are 403'd by requireSuperAdmin)
//
// Prefixes end with "/" and are matched segment-exactly below —
// "/api/me/" must NOT admit "/api/memory/..." (tenant-scoped workspace
// memory), which a bare HasPrefix("/api/me") would.
var tenantFreePrefixes = []string{"/api/auth/", "/api/me/", "/api/orgs/", "/api/teams/", "/api/admin/"}

func tenantFreePath(p string) bool {
	return tenantFreePathMethod("", p)
}

// tenantFreePathMethod is tenantFreePath plus the method-scoped public
// surfaces: marketplace READS are public for anonymous callers, so a
// signed-in but team-less viewer must not get LESS than an anonymous
// one (gate F2 — the choke used to 403 before the routing bypass could
// apply). The handlers are tenant-agnostic for a caller with no tenant.
func tenantFreePathMethod(method, p string) bool {
	// This platform-admin operation resolves its tenant from the delivery,
	// not the operator's active team. requireSuperAdmin guards the route.
	if method == http.MethodPost && strings.HasPrefix(p, "/api/webhooks/deliveries/") && strings.HasSuffix(p, "/retry") {
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/api/webhooks/deliveries/"), "/retry")
		if id != "" && !strings.Contains(id, "/") {
			return true
		}
	}
	if isPublicMarketplaceRead(method, p) {
		return true
	}
	for _, pre := range tenantFreePrefixes {
		if strings.HasPrefix(p, pre) || p == strings.TrimSuffix(pre, "/") {
			return true
		}
	}
	return false
}

// teamPathPrefix marks the routes that scope by the team in their PATH:
// the {id} of /api/teams/ is the explicit scope, and a scope header must
// not fight it — the same precedence resolveTenantScope states for its
// own forms, the more local scope wins.
const teamPathPrefix = "/api/teams/"

// applyExplicitTeamScope re-stamps a caller's identity onto the team its
// X-Iterion-Team header names (#2662): the access cookie stays the
// identity — a browser-wide artefact every tab shares — while the caller
// (a studio tab, a CLI whose base URL is assembled for it) chooses the
// team its request acts on. The grant it costs is exactly the standing a
// team switch would demand, computed by the ONE computation identityInTeam
// (role recomputed in the target team, credential facts preserved), so the
// header enables nothing a switch would refuse; a caller without standing
// takes a 403 naming the header — the same contract resolveTenantScope
// gives its ?team_id= form. Routes that scope by the team in their path
// ignore it; a team-less credential is not rescued by one (that refusal
// keeps its fail-closed contract — the header chooses a scope, it does not
// mint a team). By-id run routes never reach here with a header that
// matters: scopeRunByID resolved them to the resource's team upstream.
func (s *Server) applyExplicitTeamScope(w http.ResponseWriter, r *http.Request, id auth.Identity) (auth.Identity, bool) {
	requested := strings.TrimSpace(r.Header.Get(tenantScopeHeader))
	if requested == "" || requested == id.TeamID || strings.HasPrefix(r.URL.Path, teamPathPrefix) {
		return id, true
	}
	// allowOrgShared=false: the axis grants reads BY ID at the choke
	// point — the header re-scope costs what a team switch would demand,
	// and a plain org member's switch into the team is refused (the
	// ADR-148 review's R1141b0: letting the axis ride the header opened
	// the team's run lists and stats to it).
	resolved, ok, err := s.identityInTeam(r.Context(), id, requested, false)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "resolve standing in team %s: %v", requested, err)
		return auth.Identity{}, false
	}
	if !ok {
		httpError(w, http.StatusForbidden, "not authorised to scope this route to %s=%s", tenantScopeHeader, requested)
		return auth.Identity{}, false
	}
	return resolved, true
}

// stampAuthedContext stamps a caller identity for the routes OUTSIDE the
// by-id class: the explicit team header (#2662) re-scopes it first.
func (s *Server) stampAuthedContext(w http.ResponseWriter, r *http.Request, id auth.Identity) (context.Context, bool) {
	return s.stampIdentity(w, r, id, false)
}

// stampIdentity writes the resolved identity onto the request context —
// the auth identity always, the store-level tenant only when the identity
// carries one. A team-less identity on a tenant-scoped route is refused
// here (the ONE choke point for every requireAuth route), never handed to
// the store with an empty tenant. byID marks an identity scopeRunByID
// already re-scoped to a resource's team: that team IS the scope, and the
// explicit header must not fight it (#2662 — a by-id run stays the run's
// team whatever team the header names).
func (s *Server) stampIdentity(w http.ResponseWriter, r *http.Request, id auth.Identity, byID bool) (context.Context, bool) {
	if !byID && id.TeamID != "" {
		var ok bool
		if id, ok = s.applyExplicitTeamScope(w, r, id); !ok {
			return nil, false
		}
	}
	if !s.allowCuratorRequest(w, r, id) {
		return nil, false
	}
	ctx := auth.WithIdentity(r.Context(), id)
	if id.TeamID == "" {
		if !tenantFreePathMethod(r.Method, r.URL.Path) {
			httpError(w, http.StatusForbidden,
				"credential has no active team — switch to a team in the studio, or re-create the token/ticket with an explicit team, before calling tenant-scoped endpoints")
			return nil, false
		}
		// No tenant to stamp: tenant-free handlers read the auth
		// identity (or opt out via WithoutTenantFilter); any
		// tenant-scoped store call remains guarded fail-closed.
		return ctx, true
	}
	return store.WithIdentity(ctx, id.TeamID, id.UserID), true
}

// isSuperAdmin reports whether the request carries a platform
// super-admin identity. Local DisableAuth mode always passes — that is
// the same outcome requireAuth produces there (it synthesizes a
// super-admin identity for every request), stated directly so the
// predicate holds even when a caller sits outside the auth middleware.
func (s *Server) isSuperAdmin(r *http.Request) bool {
	if s.cfg.DisableAuth {
		return true
	}
	id, _ := auth.FromContext(r.Context())
	return id.IsSuperAdmin
}

// requireSuperAdmin wraps next, allowing only platform super-admins: the
// flag was re-derived from the account when the identity was established
// (revokeSuperAdminClaim), and a claim the standing refused is re-stated
// here (401, the reason) so a revoked session's token reads as revoked, not
// as merely unprivileged.
func (s *Server) requireSuperAdmin(next http.Handler) http.Handler {
	return s.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refusal := superAdminRefusal(r.Context()); refusal != nil {
			s.derivationError(w, r, refusal)
			return
		}
		if !s.isSuperAdmin(r) {
			httpError(w, http.StatusForbidden, "super-admin only")
			return
		}
		next.ServeHTTP(w, r)
	}))
}

// extractBearer pulls the access JWT from the Authorization header
// or the auth cookie, returning the empty string if neither is set.
func (s *Server) extractBearer(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	}
	// No legacy fallback for the ACCESS cookie — see sessionCookie.
	if v := s.sessionCookie(r, authCookieName); v != "" {
		return v
	}
	// Browsers can't attach Authorization headers to a WS upgrade,
	// so we accept ?t=<jwt> on the WS endpoints (same-origin only).
	// We match both /api/ws (the file-event hub at exactly that path)
	// and /api/ws/* (per-run streams under /api/ws/runs/<id>).
	//
	// SECURITY / future work: this branch is dead for every shipped
	// client today — the browser/cloud SPA authenticates the same-origin
	// WS via the HttpOnly cookie (it never appends ?t=), and the desktop
	// build runs the embedded server with DisableAuth=true and returns an
	// empty session token, so nothing puts a JWT in the URL (see
	// cmd/iterion-desktop/bindings.go GetSessionToken). It is kept only
	// for a future hosted-desktop-with-auth build. When that lands, do
	// NOT carry the long-lived access JWT in the URL — query strings leak
	// to access logs, proxies and Referer. Replace this with a single-use,
	// short-TTL ticket: an authenticated POST /api/ws/ticket mints an
	// opaque ticket bound to the identity, the client passes it as
	// ?ticket=, and the server consumes (and invalidates) it before the
	// upgrade.
	if t := r.URL.Query().Get("t"); t != "" && (r.URL.Path == "/api/ws" || strings.HasPrefix(r.URL.Path, "/api/ws/")) {
		return t
	}
	return ""
}

// isPublicPath reports whether the path is reachable without auth.
// Health probes + the auth/oidc bootstrap routes live here.
//
// Leaf endpoints use exact match so e.g. `/api/auth/loginXYZ` cannot
// sneak in. Namespace prefixes (`/api/auth/oidc/`, `/assets/`) keep
// HasPrefix because they intentionally cover every sub-path.
func isPublicPath(path string) bool {
	switch path {
	case "/healthz", "/readyz",
		"/api/auth/login",
		"/api/auth/password/change",
		"/api/auth/password/reset/request",
		"/api/auth/password/reset/confirm",
		"/api/auth/email/confirm",
		"/api/auth/register",
		"/api/auth/refresh",
		"/api/auth/logout",
		"/api/auth/providers",
		"/api/auth/desktop/exchange",
		"/api/auth/invitations/lookup",
		"/api/auth/invitations/accept",
		// /api/server/info carries the AuthRequired flag the SPA
		// reads before deciding whether to show Login. It must
		// always be reachable.
		"/api/server/info",
		"/", "/index.html":
		return true
	}
	if strings.HasPrefix(path, "/api/auth/oidc/") {
		return true
	}
	// The operator's legal documents (ADR-160): read by the sign-in page and
	// the public catalogue before any session exists, and owed to every
	// visitor by law. Only GET is registered under this prefix.
	if strings.HasPrefix(path, "/api/legal/") {
		return true
	}
	// The forge OAuth callback is a top-level GET navigation from the forge
	// IdP carrying no operator JWT — it authenticates via the signed state +
	// the per-flow agent-binding cookie, like the OIDC callback above.
	if path == "/api/forge/oauth/callback" || path == "/api/forge/github/app/callback" ||
		path == "/api/forge/github/app-manifest/callback" {
		return true
	}
	// Inbound webhooks authenticate themselves via a per-org token
	// (webhookAuth), not the operator JWT — bypass the JWT gate so the
	// middleware never rejects a tokened forge call as "unauthenticated".
	if strings.HasPrefix(path, "/api/webhooks/") {
		return true
	}
	// Config-share editor: self-authenticated by configShareAuth (a per-share
	// Bearer iws_ token), not the operator JWT — bypass the JWT gate.
	if strings.HasPrefix(path, "/api/config-share/") {
		return true
	}
	// Per-run X-Iterion-Run token surfaces (board MCP HTTP transport,
	// deterministic forge review publishing): the handler authenticates
	// the run token itself and 401s on a missing/unknown one, so the
	// operator-JWT gate must not front them — a sandboxed or
	// runner-launched run carries no JWT.
	if strings.HasPrefix(path, "/api/v1/mcp/") ||
		path == "/api/v1/forge/publish-review" || path == "/api/v1/forge/pull-request" || path == "/api/v1/forge/delivery-preflight" ||
		path == "/api/v1/forge/dispatch-workflow" ||
		path == "/api/v1/forge/security-alerts" || path == "/api/v1/forge/dismiss-alerts" ||
		path == "/api/v1/forge/launch-review" {
		return true
	}
	if strings.HasPrefix(path, "/assets/") || strings.HasPrefix(path, "/static/") {
		return true
	}
	if !strings.HasPrefix(path, "/api/") {
		return true
	}
	return false
}

// isPublicMarketplaceRead reports whether (method, path) is a marketplace
// endpoint readable WITHOUT authentication: browse, detail, config, and
// .botz download — all GET. The mutating + privileged endpoints
// (POST /submit, POST|DELETE …/install, GET …/moderation) stay behind
// auth. Detail (`…/bots/{slug}`) and download (`…/bots/{slug}/download`)
// share the `/bots/` prefix; install is GET-excluded already but we keep
// the suffix check explicit so the intent survives future edits.
//
// Kept separate from isPublicPath because that one is method-agnostic:
// folding a method-aware rule into it would risk opening a POST by the
// same path. The caller (authMiddleware) only bypasses auth for an
// anonymous caller, so a signed-in viewer still gets org-scoped
// visibility via requireAuth.
func isPublicMarketplaceRead(method, path string) bool {
	if method != http.MethodGet {
		return false
	}
	switch path {
	case "/api/v1/marketplace/bots", "/api/v1/marketplace/config":
		return true
	}
	if strings.HasPrefix(path, "/api/v1/marketplace/bots/") {
		return !strings.HasSuffix(path, "/install")
	}
	return false
}

// isStateChangingMethod reports whether the method can, by itself, change
// server state. The complement is the CORS "safe method" set: a browser
// sends those on plain navigation, so gating them would break ordinary
// links, and they are not a CSRF primitive.
func isStateChangingMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return false
	}
	return true
}

// originGateAllows is the single CSRF boundary for the HTTP API. It returns
// false (having written 403) when a state-changing /api/ request carries an
// Origin the deployment does not recognise.
//
// It exists as ONE gate rather than a per-handler call because the per-handler
// form (requireSafeOrigin) is opt-in, and opt-in drifts: it covered 70 of 247
// state-changing routes, leaving the credential, secret, OAuth and org-admin
// endpoints ungated. Those calls stay where they are as defence in depth; this
// gate is what makes the guarantee hold for a route nobody remembered.
//
// Why a same-site cookie is not enough on its own: SameSite=Lax only filters
// CROSS-site requests, and "site" is the registrable domain. A deployment
// served from a shared parent (iterion's own iterion.fabrique.social.gouv.fr
// under the gouv.fr public suffix, i.e. site social.gouv.fr) is same-site with
// every sibling host, so Lax attaches the session cookie to their requests.
// Nor does the CORS preflight cover it: a POST with a simple Content-Type
// (text/plain) is not preflighted, and the JSON decoders here never inspect
// Content-Type.
//
// An absent Origin still passes — that is a non-browser caller (the CLI,
// runner pods, forge webhooks), which cannot be a CSRF vector because there is
// no ambient credential to ride. Same-origin, loopback, the configured
// PublicURL and the desktop wails origins pass via isAllowedOriginReq, so the
// studio SPA, the desktop app and both public hosts are unaffected.
//
// ITERION_REQUIRE_ORIGIN=0 disables the gate for a rollback without a redeploy.
func (s *Server) originGateAllows(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, "/api/") || !isStateChangingMethod(r.Method) {
		return true
	}
	// ITERION_REQUIRE_ORIGIN is read inside requireSafeOrigin, so the switch
	// covers the ~70 handlers that call it directly as well as this gate.
	return s.requireSafeOrigin(w, r)
}

// authMiddleware is the umbrella middleware applied to every
// request. It bypasses auth for public paths, otherwise dispatches
// to a pre-built authenticated handler so the per-request hot path
// allocates no closures.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	authed := s.requireAuth(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Runs before the public-path bypass: login and password-reset are
		// public but must not be cross-origin POST-able either (login CSRF
		// forces a victim into an attacker's session).
		if !s.originGateAllows(w, r) {
			return
		}
		// CORS preflight. It carries no credentials and cannot reach a
		// business handler: every production /api route declares its method,
		// so an OPTIONS can only match the `OPTIONS /api/` responder in
		// routes(). Gating it behind auth made that responder unreachable —
		// the preflight answered 401 with no ACAO, which fails closed but
		// also made the origin allowlist it implements inert, so a legitimate
		// cross-origin client failed with an opaque 401 and no diagnostic.
		if r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		if isPublicPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		// Marketplace reads are public for anonymous callers (landing-page
		// browse / .botz download). A request that carries a credential
		// still goes through requireAuth so a signed-in viewer keeps
		// org-scoped visibility; only the no-credential case bypasses.
		// Dev mode (DisableAuth) keeps going through requireAuth so its
		// synthesized super-admin identity is injected.
		if !s.cfg.DisableAuth && s.extractBearer(r) == "" &&
			isPublicMarketplaceRead(r.Method, r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		authed.ServeHTTP(w, r)
	})
}

package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/connection"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
)

// registerForgeOAuthAppRoutes wires the per-tenant forge OAuth-app credential
// CRUD. These replace the legacy process-global env map: an admin registers (or
// later auto-creates) an OAuth app per (provider, instance), and the connect
// flow resolves it from the store — no env var, no redeploy.
func (s *Server) registerForgeOAuthAppRoutes() {
	s.mux.Handle("GET /api/teams/{id}/forge/oauth-apps", s.requireAuth(http.HandlerFunc(s.handleListForgeOAuthApps)))
	s.mux.Handle("POST /api/teams/{id}/forge/oauth-apps", s.requireAuth(http.HandlerFunc(s.handleRegisterForgeOAuthApp)))
	s.mux.Handle("DELETE /api/teams/{id}/forge/oauth-apps/{app_id}", s.requireAuth(http.HandlerFunc(s.handleDeleteForgeOAuthApp)))
	s.registerForgeGitHubManifestRoutes()
	s.registerForgeGitHubOrgsRoutes()
}

// forgeOAuthAppReq registers an OAuth app for a (provider, instance). mode
// "manual" pastes an existing client_id/client_secret; "auto" calls the forge's
// create-app API with a pasted admin token; "auto_from_connection" reuses an
// existing PAT/OAuth connection's token to create the app (no re-paste).
type forgeOAuthAppReq struct {
	Provider     string `json:"provider"`
	ForgeBaseURL string `json:"forge_base_url,omitempty"`
	Mode         string `json:"mode,omitempty"`
	ClientID     string `json:"client_id,omitempty"`
	ClientSecret string `json:"client_secret,omitempty"`
	AdminToken   string `json:"admin_token,omitempty"`   // mode=auto
	ConnectionID string `json:"connection_id,omitempty"` // mode=auto_from_connection
	Next         string `json:"next,omitempty"`          // github-manifest: studio return path
	// GitHubOrg (github-manifest): create the App UNDER this org so it can be
	// installed org-wide. Empty = the user's personal account (a private App is
	// then installable only there — the cause of "only your personal account").
	GitHubOrg string `json:"github_org,omitempty"`
	// SecurityReadOnly (github-manifest): build a WATCH-ONLY App —
	// metadata:read + vulnerability_alerts:read and nothing else — meant to be
	// installed org-wide as the Dependabot-alerts source without granting
	// write on every repository. Mutually exclusive with the Allow* options,
	// which only add write grants.
	SecurityReadOnly bool `json:"security_read_only,omitempty"`
	// AllowRepoCreation (github-manifest): request administration:write on
	// the App so iterion can CREATE repositories in the installed org
	// (opt-in — the connect wizard surfaces it as a visible checkbox;
	// absent keeps the least-privilege baseline).
	AllowRepoCreation bool `json:"allow_repo_creation,omitempty"`
	// AllowAppDelivery (github-manifest): request workflows:write +
	// packages:write so a bot can publish the CI that builds an app and the
	// image it produces. Without them GitHub REFUSES a push touching
	// .github/workflows/**, which blocks the build-and-deploy chain at its
	// first step. Opt-in: workflows:write means the holder can run arbitrary
	// code in CI.
	AllowAppDelivery bool `json:"allow_app_delivery,omitempty"`
	// AllowSecurityRead (github-manifest): request vulnerability_alerts:read
	// so a bot can read the org's Dependabot alerts (see
	// docs/forge-security-read.md). Opt-in: alert data names every
	// vulnerable dependency of every repo, and at run time it is minted only
	// into the dedicated security-read token, never the runtime forge one.
	// Without it here, an existing App has to be edited on GitHub by hand
	// and re-approved by an org admin.
	AllowSecurityRead bool `json:"allow_security_read,omitempty"`
	// AllowProjectBoard (github-manifest): request organization_projects:write
	// so iterion can read the org's Projects v2 board and reflect native card
	// transitions onto its Status field (ADR-097, docs/github-board-sync.md).
	// Opt-in: it is an ORG-level grant spanning every project the org owns,
	// not only the installed repositories, and at run time it is minted per
	// board call only — the cached runtime token never carries it. Without it
	// here, an existing App has to be edited on GitHub by hand and the new
	// grant re-approved by an org owner.
	AllowProjectBoard bool `json:"allow_project_board,omitempty"`
	// AllowSecurityAlerts (github-manifest): request security_events:write +
	// vulnerability_alerts:write so the server can read a repository's
	// code-scanning and Dependabot alerts and dismiss them for a posture bot
	// (ADR-177, docs/forge-security-alerts.md). Opt-in, because a dismissal
	// hides an alert. At run time they are minted per server call only,
	// narrowed to one repository and one permission, and never reach a run.
	// Without it here, an existing App has to be edited on GitHub by hand
	// and the new grant re-approved by an org owner.
	AllowSecurityAlerts bool `json:"allow_security_alerts,omitempty"`
	// WebhookBaseURL (manual and auto modes) is the hook base every
	// connection made through this app inherits unless it pins its own — for
	// an instance that only delivers to allowlisted hosts
	// (forge.ForgeOAuthApp.WebhookBaseURL). Validated like the connection's
	// own pin: absolute http(s), host only. The GitHub manifest flow takes
	// none: GitHub delivers anywhere.
	WebhookBaseURL string `json:"webhook_base_url,omitempty"`
}

func (s *Server) handleListForgeOAuthApps(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID := r.PathValue("id")
	if !s.canViewTeam(r.Context(), id, teamID) {
		httpError(w, http.StatusForbidden, "not a member")
		return
	}
	apps, err := s.forgeOAuthApps.ListByTenant(store.WithTenant(r.Context(), teamID), teamID)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "list oauth apps: %v", err)
		return
	}
	// The platform's apps serve this team too: listed read-only so the
	// connect wizard offers OAuth on the instances they cover.
	platform, err := s.listPlatformForgeOAuthApps(r.Context())
	if err != nil {
		httpError(w, http.StatusInternalServerError, "list platform oauth apps: %v", err)
		return
	}
	// Platform rows are the deployment's, shown to the team read-only: who
	// registered them is a platform fact a team viewer has no business with.
	for i := range platform {
		platform[i].CreatedBy = ""
	}
	apps = append(apps, platform...)
	for i := range apps {
		// Installable = a manifest-created GitHub App whose private key we hold,
		// so it can be INSTALLED (least-privilege github_app), not only OAuth-used.
		apps[i].Installable = len(apps[i].SealedPrivateKey) > 0
		apps[i].LogoUploadURL = apps[i].DeriveLogoUploadURL()
		apps[i].SealedSecret = nil     // defensive — also json:"-"
		apps[i].SealedPrivateKey = nil // defensive — also json:"-"
	}
	writeJSON(w, map[string]any{"apps": apps})
}

func (s *Server) handleRegisterForgeOAuthApp(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID := r.PathValue("id")
	if !s.canManageTeam(r.Context(), id, teamID) {
		httpError(w, http.StatusForbidden, "admin or owner required")
		return
	}
	var req forgeOAuthAppReq
	if !decodeJSON(w, r, &req) {
		return
	}
	provider := forge.Provider(strings.TrimSpace(req.Provider))
	if !provider.Valid() {
		httpError(w, http.StatusBadRequest, "unknown provider %q", req.Provider)
		return
	}
	mode := strings.TrimSpace(req.Mode)
	if mode == "" {
		mode = "manual"
	}
	switch mode {
	case "manual":
		clientID := strings.TrimSpace(req.ClientID)
		clientSecret := strings.TrimSpace(req.ClientSecret)
		if clientID == "" || clientSecret == "" {
			httpError(w, http.StatusBadRequest, "client_id and client_secret are required for mode=manual")
			return
		}
		webhookBase, err := canonicalWebhookBaseURL(req.WebhookBaseURL)
		if err != nil {
			httpError(w, http.StatusBadRequest, "%v", err)
			return
		}
		app, err := s.createForgeOAuthApp(r, teamID, id.UserID, provider, req.ForgeBaseURL, clientID, clientSecret, "", false, mode, githubAppFacts{WebhookBaseURL: webhookBase})
		if err != nil {
			s.writeForgeOAuthAppError(w, err)
			return
		}
		writeJSON(w, app)
	case "auto", "auto_from_connection":
		s.autoCreateForgeOAuthApp(w, r, teamID, id.UserID, provider, mode, req)
	default:
		httpError(w, http.StatusBadRequest, "unknown mode %q", mode)
	}
}

// autoCreateForgeOAuthApp obtains an admin token (pasted, or reused from an
// existing connection), calls the forge's create-app API, then persists the
// returned credentials — so the operator never hand-creates the app on the
// forge or pastes its secret.
func (s *Server) autoCreateForgeOAuthApp(w http.ResponseWriter, r *http.Request, teamID, userID string, provider forge.Provider, mode string, req forgeOAuthAppReq) {
	baseURL := forge.CanonicalBaseURL(provider, req.ForgeBaseURL)
	var adminToken string
	switch mode {
	case "auto":
		adminToken = strings.TrimSpace(req.AdminToken)
		if adminToken == "" {
			httpError(w, http.StatusBadRequest, "admin_token is required for mode=auto")
			return
		}
	case "auto_from_connection":
		connID := strings.TrimSpace(req.ConnectionID)
		if connID == "" {
			httpError(w, http.StatusBadRequest, "connection_id is required for mode=auto_from_connection")
			return
		}
		conn, ok := s.forgeConnForTenant(w, r, teamID, connID)
		if !ok {
			return // forgeConnForTenant already wrote the 404
		}
		tok, err := connection.ForgeAdminToken(s.sealer, conn)
		if err != nil {
			httpError(w, http.StatusInternalServerError, "open connection token: %v", err)
			return
		}
		adminToken = tok
		if strings.TrimSpace(req.ForgeBaseURL) == "" {
			baseURL = conn.BaseURL() // default to the connection's instance
		}
	}

	// The hook base is a fact about the instance, whatever created the app.
	webhookBase, err := canonicalWebhookBaseURL(req.WebhookBaseURL)
	if err != nil {
		httpError(w, http.StatusBadRequest, "%v", err)
		return
	}
	prov, err := s.forgeOAuthAppProvisioner(provider, baseURL, adminToken)
	if err != nil {
		httpError(w, http.StatusBadRequest, "%v", err)
		return
	}
	creds, err := prov.CreateOAuthApp(r.Context(), forge.OAuthAppSpec{
		Name:         "iterion",
		RedirectURI:  s.forgeOAuthRedirectURI(),
		Scopes:       forgeDefaultOAuthScopes(provider),
		Confidential: true,
	})
	if err != nil {
		s.writeForgeOAuthAppError(w, err)
		return
	}
	app, err := s.createForgeOAuthApp(r, teamID, userID, provider, baseURL, creds.ClientID, creds.ClientSecret, creds.ProviderAppID, true, mode, githubAppFacts{WebhookBaseURL: webhookBase})
	if err != nil {
		s.writeForgeOAuthAppError(w, err)
		return
	}
	writeJSON(w, app)
}

func (s *Server) handleDeleteForgeOAuthApp(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID := r.PathValue("id")
	if !s.canManageTeam(r.Context(), id, teamID) {
		httpError(w, http.StatusForbidden, "admin or owner required")
		return
	}
	appID := r.PathValue("app_id")
	ctx := store.WithTenant(r.Context(), teamID)
	app, err := s.forgeOAuthApps.Get(ctx, appID)
	if err != nil || app.TenantID != teamID {
		httpError(w, http.StatusNotFound, "oauth app not found")
		return
	}
	// Refuse to strand a connection. Now that a Connection names the app whose
	// key mints its installation tokens, deleting that app out from under it
	// would leave a connection that cannot mint — and the failure would surface
	// later, in the background refresh worker, far from this action.
	if used, err := s.connectionsUsingOAuthApp(ctx, teamID, appID); err != nil {
		httpError(w, http.StatusInternalServerError, "check connections using this app: %v", err)
		return
	} else if len(used) > 0 {
		httpError(w, http.StatusConflict,
			"%d connection(s) still authenticate through this app (%s) — remove them first, then delete the app",
			len(used), strings.Join(used, ", "))
		return
	}
	if err := s.forgeOAuthApps.Delete(ctx, appID); err != nil {
		httpError(w, http.StatusInternalServerError, "delete oauth app: %v", err)
		return
	}
	s.auditTenant(r, teamID, "forge.oauth_app.deleted", "forge_oauth_app", appID, nil)
	w.WriteHeader(http.StatusNoContent)
}

// createForgeOAuthApp seals the client_secret, persists the app row, and audits
// it. Shared by the manual-register handler and (later) the auto-create modes —
// connectionsUsingOAuthApp returns the display names of a team's connections
// that are bound to an app record, so deletion can refuse with a message naming
// what would break rather than a bare conflict.
func (s *Server) connectionsUsingOAuthApp(ctx context.Context, teamID, appID string) ([]string, error) {
	if s.forgeConnections == nil {
		return nil, nil
	}
	conns, err := s.forgeConnections.ListByTenant(ctx, teamID)
	if err != nil {
		return nil, err
	}
	var used []string
	for _, c := range conns {
		if c.OAuthAppID == appID {
			name := c.DisplayName
			if name == "" {
				name = c.ID
			}
			used = append(used, name)
		}
	}
	return used, nil
}

// githubAppFacts carries the GitHub-App-only attributes of a forge app record.
// They travel together (a manifest conversion produces all of them at once, and
// every non-GitHub mode leaves all of them empty), so they are one parameter
// rather than four positional strings.
// githubAppFacts carries what a GitHub-manifest creation learned about the
// App, plus the one registration-time fact every provider may carry: the
// hook base its connections inherit.
type githubAppFacts struct {
	// WebhookBaseURL is forge.ForgeOAuthApp.WebhookBaseURL, already canonical.
	WebhookBaseURL string
	// ManageURL deep-links the App's settings page for operator cleanup.
	ManageURL string
	// Slug is the github.com/apps/<slug> segment used to build the install URL.
	Slug string
	// PrivateKeyPEM is sealed on store; its presence is what makes an app
	// INSTALLABLE rather than merely OAuth-authorizable.
	PrivateKeyPEM string
	// OwnerLogin is the account the App belongs to — the discriminator once a
	// tenant holds one App per org.
	OwnerLogin string
	// SecurityReadOnly marks the App as watch-only (see
	// ForgeOAuthApp.SecurityReadOnly); every connection installed from it is
	// stamped forge.PurposeSecurityRead.
	SecurityReadOnly bool
}

// the latter pass the client_id/client_secret they got back from the forge.
// Returns the stored app with SealedSecret nilled, ready to serialise.
func (s *Server) createForgeOAuthApp(r *http.Request, teamID, userID string, provider forge.Provider, rawBaseURL, clientID, clientSecret, providerAppID string, autoCreated bool, mode string, gh githubAppFacts) (forge.ForgeOAuthApp, error) {
	appManageURL, appSlug, privateKeyPEM := gh.ManageURL, gh.Slug, gh.PrivateKeyPEM
	baseURL := forge.CanonicalBaseURL(provider, rawBaseURL)
	appID := uuid.NewString()
	sealed, err := forge.SealOAuthAppSecret(s.sealer, appID, clientSecret)
	if err != nil {
		return forge.ForgeOAuthApp{}, fmt.Errorf("seal secret: %w", err)
	}
	// A manifest-created GitHub App also carries a private key — seal it (bound
	// to this record id) so the least-privilege github_app install path can mint
	// installation tokens. Other connect modes pass "".
	var sealedKey []byte
	if privateKeyPEM != "" {
		sealedKey, err = forge.SealForgeAppPrivateKey(s.sealer, appID, privateKeyPEM)
		if err != nil {
			return forge.ForgeOAuthApp{}, fmt.Errorf("seal app key: %w", err)
		}
	}
	now := time.Now().UTC()
	app := forge.ForgeOAuthApp{
		ID: appID, TenantID: teamID, Provider: provider, ForgeBaseURL: baseURL,
		ClientID: clientID, SealedSecret: sealed, RedirectURI: s.forgeOAuthRedirectURI(),
		ProviderAppID: providerAppID, AutoCreated: autoCreated, AppManageURL: appManageURL,
		AppSlug: appSlug, SealedPrivateKey: sealedKey, OwnerLogin: gh.OwnerLogin,
		SecurityReadOnly: gh.SecurityReadOnly, WebhookBaseURL: gh.WebhookBaseURL,
		CreatedBy: userID, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.forgeOAuthApps.Create(store.WithTenant(r.Context(), teamID), app); err != nil {
		return forge.ForgeOAuthApp{}, err
	}
	meta := map[string]any{
		"provider": provider, "mode": mode, "instance": baseURL, "auto_created": autoCreated,
		"webhook_base_url": gh.WebhookBaseURL,
	}
	if teamID == secrets.PlatformTenantID {
		s.auditPlatform(r, teamID, "forge.oauth_app.created", "forge_oauth_app", appID, meta)
	} else {
		s.auditTenant(r, teamID, "forge.oauth_app.created", "forge_oauth_app", appID, meta)
	}
	app.SealedSecret = nil
	app.Platform = teamID == secrets.PlatformTenantID
	return app, nil
}

// writeForgeOAuthAppError maps store / provider errors to HTTP responses,
// including the auto-create scope errors used in a later step. The two
// forge-shaped refusals keep their own wording (they name the remedy); the
// rest goes through the shared upstream table, so a rate limit reads as one
// and only an iterion fault reaches 500.
func (s *Server) writeForgeOAuthAppError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, forge.ErrOAuthAppExists):
		httpError(w, http.StatusConflict, "%v", err)
	case errors.Is(err, forge.ErrForbidden):
		writeJSONStatus(w, http.StatusForbidden, map[string]any{
			"error":  "insufficient_scope",
			"detail": "the token can't create an OAuth app on this instance — GitLab needs an instance-admin token; or paste an existing client_id/client_secret instead",
		})
	case errors.Is(err, forge.ErrUnauthorized):
		httpError(w, http.StatusBadRequest, "the token was rejected by the forge")
	case writeForgeUpstreamError(w, err, "%v", err):
	default:
		httpError(w, http.StatusInternalServerError, "%v", err)
	}
}

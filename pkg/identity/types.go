// Package identity owns the multitenant user/team/membership domain.
//
// Concepts:
//   - User: a person who can authenticate. Email is unique.
//   - Team: a tenant boundary. Every Run, ApiKey, Event, Audit entry
//     is partitioned by Team.ID.
//   - Membership: (User, Team, Role) triple. A user can belong to
//     many teams; the active team lives in the JWT.
//   - Invitation: pending offer to join a Team. Bearer-token URL
//     consumed by /auth/invitations/accept.
//   - OIDCLink: external IdP identity bound to a User (one per
//     provider). Used to log in without password.
//
// Storage is abstracted via Store; pkg/identity/mongo.go is the
// production impl, pkg/identity/memory.go is the in-process impl
// that other packages' tests use.
package identity

import (
	"errors"
	"net/mail"
	"slices"
	"strings"
	"time"
)

// Role is the per-team RBAC level. Order matters for comparison.
type Role string

const (
	RoleViewer Role = "viewer"
	RoleMember Role = "member"
	RoleAdmin  Role = "admin"
	RoleOwner  Role = "owner"
	// RoleConfigEditor is an ORTHOGONAL least-privilege capability, NOT a rung
	// on the viewer<member<admin<owner ladder (ADR-078): it grants exactly one
	// thing — edit this team's config-shares — and nothing else. It ranks 0, so
	// AtLeast never places it in the ladder (it is neither ≥ viewer nor is any
	// ladder role ≥ it), yet Valid() accepts it so it round-trips through the
	// JWT claim and the member-management API. Standard team gates admit
	// AtLeast(RoleViewer) (equivalent to the old Valid() for the four ladder
	// roles), which excludes this; only canEditConfigShares admits it.
	RoleConfigEditor Role = "config_editor"
)

// rank gives a totally-ordered weight so callers can express
// "requires at least Admin" without a switch ladder.
func (r Role) rank() int {
	switch r {
	case RoleViewer:
		return 1
	case RoleMember:
		return 2
	case RoleAdmin:
		return 3
	case RoleOwner:
		return 4
	}
	return 0
}

// AtLeast reports whether r confers all permissions of want.
func (r Role) AtLeast(want Role) bool {
	haveRank := r.rank()
	wantRank := want.rank()
	if haveRank == 0 || wantRank == 0 {
		return false
	}
	return haveRank >= wantRank
}

// Valid reports whether r is an assignable role — the four ladder roles plus
// the orthogonal config_editor capability (rank 0, so ladder comparisons
// exclude it, but it is still a real, storable, JWT-round-trippable role).
func (r Role) Valid() bool { return r.rank() > 0 || r == RoleConfigEditor }

// OrgRole is the org-level RBAC level — coarser than the per-team
// Role: an org member is granted access to 0..N teams within the org,
// each with its own Role. Order matters for comparison.
type OrgRole string

const (
	OrgRoleMember OrgRole = "member"
	OrgRoleAdmin  OrgRole = "admin"
	OrgRoleOwner  OrgRole = "owner"
)

// rank gives a totally-ordered weight (mirrors Role.rank).
func (r OrgRole) rank() int {
	switch r {
	case OrgRoleMember:
		return 1
	case OrgRoleAdmin:
		return 2
	case OrgRoleOwner:
		return 3
	}
	return 0
}

// AtLeast reports whether r confers all permissions of want.
func (r OrgRole) AtLeast(want OrgRole) bool {
	haveRank := r.rank()
	wantRank := want.rank()
	if haveRank == 0 || wantRank == 0 {
		return false
	}
	return haveRank >= wantRank
}

// Valid reports whether r is one of the three known org roles.
func (r OrgRole) Valid() bool { return r.rank() > 0 }

// OrgRoleForTeamRole maps a team Role to the org membership a team grant
// mirrors up to (an SSO grant, an accepted invitation that names no org role):
// every ladder role, owner included, is an org MEMBER. A team rank is a rank
// in that team and nowhere else: an org admin manages every team of the org,
// its roster and its sign-in, which is a separate decision an org-role write
// or an invitation naming the org role makes on purpose (ADR-048, as amended
// 2026-11-26).
func OrgRoleForTeamRole(r Role) OrgRole {
	if r.AtLeast(RoleViewer) {
		return OrgRoleMember
	}
	// A capability OUTSIDE the ladder (config_editor, rank 0) confers no org
	// role — it must not mirror up to an org membership (ADR-078), else it
	// would pass canViewOrg. Login still resolves the org context with an empty
	// OrgRole, which the org gates reject.
	return ""
}

// InvitationOrgRole is the org membership accepting an invitation at team
// role `role` writes, given the org role the invitation names: none for a
// capability off the ladder (config_editor, ADR-078), whatever it names;
// the named role when it is a valid one; an org member otherwise. An
// invitation minted before invitations named their org role reads as naming
// none.
func InvitationOrgRole(role Role, named OrgRole) OrgRole {
	mirror := OrgRoleForTeamRole(role)
	if mirror == "" {
		return ""
	}
	if named.Valid() {
		return named
	}
	return mirror
}

// UserStatus tracks whether the user can log in. Disabled users
// retain their data but every login attempt is rejected.
type UserStatus string

const (
	UserStatusActive   UserStatus = "active"
	UserStatusDisabled UserStatus = "disabled"
	// UserStatusPendingPasswordChange forces the user to set a new
	// password on next login. Used by bootstrap admin and admin-
	// initiated resets.
	UserStatusPendingPasswordChange UserStatus = "pending_password_change"
	// UserStatusErased marks an account erased by anonymization (GDPR
	// art. 17): its row keeps the id — the pseudonym every owner_id,
	// actor_id and created_by still names — under an ErasedEmail marker,
	// with no name, no password, no SSO link, no session and no
	// membership. No sign-in of any kind opens on it and no console write
	// revives it: the status is terminal, written by Store.MarkUserErased
	// (which keeps the address while the erasure runs) and Store.EraseUser
	// (which replaces it with the marker) only.
	UserStatusErased UserStatus = "erased"
)

// SignInRefused reports whether no session may be opened or continued on
// an account of this status — a disabled one, and an erased one. Every
// gate that used to ask "is it disabled?" asks this instead, so the
// erased status is refused at every site the disabled one is.
func (s UserStatus) SignInRefused() bool {
	return s == UserStatusDisabled || s == UserStatusErased
}

// SignInRefusingStatuses lists the statuses SignInRefused reports, as the
// IfNotStatus precondition a credential or login write names: the write
// refuses an account a deactivation or an erasure reached first. A fresh
// slice each call, so a caller may append to it.
func SignInRefusingStatuses() []UserStatus {
	return []UserStatus{UserStatusDisabled, UserStatusErased}
}

// ErasedEmailDomain is the domain of the marker an erased account's email
// is replaced with. `.invalid` is reserved by RFC 2606 and resolves
// nowhere, so the marker can never be a deliverable address, and both
// stores refuse to create an account under it (ErrReservedEmail), so the
// marker can never collide with a row a person registered.
const ErasedEmailDomain = "erased.invalid"

// ErasedEmail is the marker that replaces the email of the erased account
// id: unique per account, since the id is, so the unique index on `email`
// admits every erasure.
func ErasedEmail(id string) string {
	return NormalizeEmail("erased-" + id + "@" + ErasedEmailDomain)
}

// IsErasedEmail reports whether email is an erasure marker (any address
// under ErasedEmailDomain).
func IsErasedEmail(email string) bool {
	return strings.HasSuffix(NormalizeEmail(email), "@"+ErasedEmailDomain)
}

// User is a person account.
type User struct {
	ID            string     `bson:"_id" json:"id"`
	Email         string     `bson:"email" json:"email"`
	Name          string     `bson:"name,omitempty" json:"name,omitempty"`
	PasswordHash  string     `bson:"password_hash,omitempty" json:"-"`
	Status        UserStatus `bson:"status" json:"status"`
	IsSuperAdmin  bool       `bson:"is_super_admin,omitempty" json:"is_super_admin,omitempty"`
	CreatedAt     time.Time  `bson:"created_at" json:"created_at"`
	UpdatedAt     time.Time  `bson:"updated_at" json:"updated_at"`
	LastLoginAt   *time.Time `bson:"last_login_at,omitempty" json:"last_login_at,omitempty"`
	FailedLogins  int        `bson:"failed_logins,omitempty" json:"-"`
	LockedUntil   *time.Time `bson:"locked_until,omitempty" json:"-"`
	DefaultTeamID string     `bson:"default_team_id,omitempty" json:"default_team_id,omitempty"`
	// DefaultOrgID is the user's preferred active org for new sessions.
	DefaultOrgID string `bson:"default_org_id,omitempty" json:"default_org_id,omitempty"`
	// GitHubOrgs are the user's GitHub org logins, captured via a read:org grant
	// (the "create a GitHub App" org picker) or at GitHub SSO login. Used only as
	// UI hints (the org dropdown); never an authorization input.
	GitHubOrgs []string `bson:"github_orgs,omitempty" json:"github_orgs,omitempty"`
	// EmailHistory is every address the account has held, the current one
	// included, normalized. A unique multikey index holds each address to one
	// account until that account is erased, so an address the account left
	// cannot name another person: an erasure reaches the traces of every
	// address in the list (invitations, run-note authors, audit rows) and
	// no one else's. Empty on a row written before the field existed: its
	// current address is held by the email index alone.
	EmailHistory []string `bson:"email_history,omitempty" json:"-"`
}

// TeamStatus controls whether a team (org) can run work. An empty
// value reads as active (back-compat for rows created before the field
// existed) — always go through Team.EffectiveStatus.
type TeamStatus string

const (
	TeamStatusActive    TeamStatus = "active"
	TeamStatusSuspended TeamStatus = "suspended" // no run launches; super-admin only
	TeamStatusReadOnly  TeamStatus = "read_only" // login + reads OK, no run launches
	// TeamStatusPendingDeletion marks an org soft-deleted: blocked like a
	// suspension, awaiting the nightly sweeper which hard-purges it once
	// Org.PurgeAfter has passed. Restorable until then. Org-only today.
	TeamStatusPendingDeletion TeamStatus = "pending_deletion"
)

// ValidTeamStatus reports whether s is one of the known statuses.
func ValidTeamStatus(s TeamStatus) bool {
	switch s {
	case TeamStatusActive, TeamStatusSuspended, TeamStatusReadOnly, TeamStatusPendingDeletion:
		return true
	}
	return false
}

// Team is a working sub-unit within an Org and the resource tenant:
// every business object (run, key, event, board, forge connection,
// secret) is partitioned by Team.ID. Members, SSO, billing and the
// monthly budget live one level up on the parent Org (see Org).
type Team struct {
	ID string `bson:"_id" json:"id"`
	// OrgID is the parent organization. Every team belongs to exactly
	// one Org; the teams→orgs backfill sets this on legacy rows.
	OrgID     string    `bson:"org_id,omitempty" json:"org_id,omitempty"`
	Name      string    `bson:"name" json:"name"`
	Slug      string    `bson:"slug" json:"slug"`
	CreatedBy string    `bson:"created_by,omitempty" json:"created_by,omitempty"`
	CreatedAt time.Time `bson:"created_at" json:"created_at"`
	UpdatedAt time.Time `bson:"updated_at" json:"updated_at"`
	// Personal is true for the team auto-created when a user signs
	// up without an invitation. Used to label the UI and to prevent
	// inviting other users into someone's personal space.
	Personal bool `bson:"personal,omitempty" json:"personal,omitempty"`

	// Lifecycle (super-admin managed). Empty Status == active. A team
	// can be suspended independently of its org; the org's status gates
	// all of its teams.
	Status        TeamStatus `bson:"status,omitempty" json:"status,omitempty"`
	SuspendedAt   *time.Time `bson:"suspended_at,omitempty" json:"suspended_at,omitempty"`
	SuspendedBy   string     `bson:"suspended_by,omitempty" json:"suspended_by,omitempty"`
	SuspendReason string     `bson:"suspend_reason,omitempty" json:"suspend_reason,omitempty"`

	// Per-team limits, read by the one limit resolver (ADR-175 D0): 0
	// inherits the next layer, a negative value is explicitly unbounded at
	// this layer, a positive value is the limit.
	// MaxConcurrentRuns caps simultaneously active (queued + running)
	// runs for the team.
	MaxConcurrentRuns int `bson:"max_concurrent_runs,omitempty" json:"max_concurrent_runs,omitempty"`
	// LaunchRatePerMin caps run-launch requests per minute (token
	// bucket, burst = the same value).
	LaunchRatePerMin int `bson:"launch_rate_per_min,omitempty" json:"launch_rate_per_min,omitempty"`
	// MaxConcurrentRunsOverride and LaunchRatePerMinOverride are the
	// platform's word on the two executor caps above, written by a
	// super-admin alone (PUT /api/admin/teams/{id}/caps-override). The
	// team's own value, the org admin's, never lifts the team past the
	// platform default, even one set after it was written; an override
	// does, and it wins over the team's own value. 0 is no override; a
	// negative value is explicitly unbounded; a positive value is the cap.
	MaxConcurrentRunsOverride int `bson:"max_concurrent_runs_override,omitempty" json:"max_concurrent_runs_override,omitempty"`
	LaunchRatePerMinOverride  int `bson:"launch_rate_per_min_override,omitempty" json:"launch_rate_per_min_override,omitempty"`
	// MonthlyRunQuota and MonthlyCostCapUSD are the team's CEILINGS under
	// its org's monthly budget (ADR-175 D2): the most this team may consume
	// of the org's month, counted on orgusage.TeamSubject. A ceiling
	// contains a team and promises it nothing; the ceilings of one org may
	// sum past the org's limit.
	//
	// Their storage keys are NOT monthly_run_quota / monthly_cost_cap_usd:
	// team documents written while the team was the org (June 2026) still
	// carry the org's budget under those keys — the org backfill left them
	// in place — and reading them as ceilings would bind teams to limits
	// nobody set as ceilings.
	MonthlyRunQuota   int     `bson:"ceiling_monthly_run_quota,omitempty" json:"monthly_run_quota,omitempty"`
	MonthlyCostCapUSD float64 `bson:"ceiling_monthly_cost_cap_usd,omitempty" json:"monthly_cost_cap_usd,omitempty"`

	// RunnerPool names the sovereign runner pool (#2029) every run of this
	// team MUST execute on. Empty = the shared default pool. Written ONLY
	// through the super-admin runner-pool route (PatchTeam $set): the other
	// team writers are whole-document replaces whose stale copy would
	// silently unmap the team — the field survives them only once they are
	// patches too. The publisher reads it FRESH and refuses the launch on a
	// store error: an unmapped read must never fail open onto the shared
	// pool.
	RunnerPool string `bson:"runner_pool,omitempty" json:"runner_pool,omitempty"`

	// LLMFallback names the team's credential-fallback policy. Empty (or
	// LLMFallbackPlatform, the default) walks the shared tiers — org, pool,
	// platform — as always. LLMFallbackNone is the sovereign posture: the
	// launch consults ONLY the team's own credentials (its BYOK keys, its
	// OAuth forfaits), and an LLM route nothing of the team's funds refuses
	// the launch by name — no shared credential is ever sealed into the
	// team's runs. Written ONLY through the super-admin llm-fallback route
	// (PatchTeam $set): like RunnerPool, the other team writers are
	// whole-document replaces that would silently reset the policy. The
	// publisher reads it FRESH and refuses the launch on a store error or
	// an unknown value.
	LLMFallback string `bson:"llm_fallback,omitempty" json:"llm_fallback,omitempty"`

	// RunVisibility names who beyond the team may READ the team's runs by
	// id (ADR-148). Empty (or RunVisibilityTeam, the default) keeps runs
	// team-private: only standings in the team see them. RunVisibilityOrg
	// admits any org-membership of the team's parent org as a viewer at
	// the run-by-id choke point — never an action. Written ONLY through
	// the org-gated run-visibility route (PatchTeam $set): like
	// RunnerPool, whole-document writers would silently reset the axis.
	// The choke point reads it FRESH on every request; an unknown value
	// reads as team-private (a typo'd boundary field must not open runs).
	RunVisibility string `bson:"run_visibility,omitempty" json:"run_visibility,omitempty"`
}

// Credential-fallback policies a team may hold on Team.LLMFallback. The
// empty value reads as LLMFallbackPlatform: the shared tiers stay the
// fallback chain.
const (
	LLMFallbackPlatform = "platform"
	LLMFallbackNone     = "none"
)

// ValidLLMFallback reports whether s is a policy the publisher honours. An
// unknown value is never read as the default — the launch refuses naming
// it (a typo'd boundary field must not silently re-open the shared tiers).
func ValidLLMFallback(s string) bool {
	switch s {
	case "", LLMFallbackPlatform, LLMFallbackNone:
		return true
	}
	return false
}

// Run visibility axis values (ADR-148). The empty value reads as
// RunVisibilityTeam: the runs stay team-private.
const (
	RunVisibilityTeam = ""
	RunVisibilityOrg  = "org"
)

// ValidRunVisibility reports whether s is a value the run-by-id choke
// point honours. An unknown value is never read as the default — the
// route refuses setting it, and the choke point treats it as
// team-private (a typo'd boundary field must not open runs).
func ValidRunVisibility(s string) bool {
	switch s {
	case RunVisibilityTeam, RunVisibilityOrg:
		return true
	}
	return false
}

// EffectiveStatus treats an empty status (legacy rows) as active.
func (t Team) EffectiveStatus() TeamStatus {
	if t.Status == "" {
		return TeamStatusActive
	}
	return t.Status
}

// Suspended reports whether the team is suspended (no run launches).
func (t Team) Suspended() bool { return t.EffectiveStatus() == TeamStatusSuspended }

// CanLaunch reports whether the team may launch new runs — false when
// suspended or read-only.
func (t Team) CanLaunch() bool {
	switch t.EffectiveStatus() {
	case TeamStatusSuspended, TeamStatusReadOnly:
		return false
	default:
		return true
	}
}

// Org is the top-level tenant grouping: the billing/identity boundary
// that owns SSO, the member roster, the plan + monthly budget, and
// control-plane audit. Resources stay partitioned by Team.ID; an Org
// groups one or more Teams (see Team.OrgID).
type Org struct {
	ID        string    `bson:"_id" json:"id"`
	Name      string    `bson:"name" json:"name"`
	Slug      string    `bson:"slug" json:"slug"`
	CreatedBy string    `bson:"created_by,omitempty" json:"created_by,omitempty"`
	CreatedAt time.Time `bson:"created_at" json:"created_at"`
	UpdatedAt time.Time `bson:"updated_at" json:"updated_at"`
	// Personal is true for the org auto-created on a password signup
	// (one personal org wrapping one personal team) — preserves the
	// single-user UX. Personal orgs reject member invitations.
	Personal bool `bson:"personal,omitempty" json:"personal,omitempty"`
	// MigratedFromTeamID records the source team when this org was
	// created by the teams→orgs backfill. It is the idempotency key
	// (re-running the backfill finds the existing org) and the handle
	// the --reverse path uses to undo the migration.
	MigratedFromTeamID string `bson:"migrated_from_team_id,omitempty" json:"migrated_from_team_id,omitempty"`

	// Lifecycle (super-admin managed). Empty Status == active. An org's
	// status gates every team within it.
	Status        TeamStatus `bson:"status,omitempty" json:"status,omitempty"`
	SuspendedAt   *time.Time `bson:"suspended_at,omitempty" json:"suspended_at,omitempty"`
	SuspendedBy   string     `bson:"suspended_by,omitempty" json:"suspended_by,omitempty"`
	SuspendReason string     `bson:"suspend_reason,omitempty" json:"suspend_reason,omitempty"`

	// PurgeAfter is set when the org is soft-deleted (Status ==
	// pending_deletion): the instant the nightly sweeper may hard-purge it.
	// Cleared on restore. nil for orgs not pending deletion.
	PurgeAfter *time.Time `bson:"purge_after,omitempty" json:"purge_after,omitempty"`

	// Monthly budget (super-admin managed). Zero means "inherit the
	// platform default". Enforced pre-launch against the org-keyed
	// usage counter, which sums every team in the org.
	MonthlyRunQuota  int   `bson:"monthly_run_quota,omitempty" json:"monthly_run_quota,omitempty"`
	MemoryQuotaBytes int64 `bson:"memory_quota_bytes,omitempty" json:"memory_quota_bytes,omitempty"`
	// MonthlyCostCapUSD caps the month's metered LLM spend in USD
	// across the whole org (a soft cap: in-flight runs finish; new
	// launches are denied once crossed).
	MonthlyCostCapUSD float64 `bson:"monthly_cost_cap_usd,omitempty" json:"monthly_cost_cap_usd,omitempty"`

	// ForkAuthorRunQuota / ForkAuthorCostCapUSD are the fork review lane's
	// PER-CONTRIBUTOR bound (ADR-162 decision 5, Q4): the runs and dollars
	// one outside pull-request author may spend per month reviewing their
	// forks, metered on orgusage.ForkAuthorSubject beside the org's own
	// quota. Ladder: a NEGATIVE value is the explicit `unbounded` escape
	// hatch; 0 inherits the platform default (20 runs / $20 unless the
	// operator set otherwise); positive is the cap. Super-admin managed,
	// like the org's own budget.
	ForkAuthorRunQuota   int     `bson:"fork_author_run_quota,omitempty" json:"fork_author_run_quota,omitempty"`
	ForkAuthorCostCapUSD float64 `bson:"fork_author_cost_cap_usd,omitempty" json:"fork_author_cost_cap_usd,omitempty"`

	// RequireProvisionApproval (org-admin managed) parks any repo-bot
	// provisioning requested by a TEAM admin as a pending approval an ORG
	// admin must approve before anything is created forge-side. Org
	// admins (and super-admins) provisioning themselves are not gated.
	// Off by default — existing orgs keep the direct-provision behaviour.
	RequireProvisionApproval bool `bson:"require_provision_approval,omitempty" json:"require_provision_approval,omitempty"`

	// CredentialAudience decides which of the org's teams may spend the
	// org's OWN shared LLM credentials (the org tier). Its zero value
	// admits NOBODY: lending a key is an explicit act, so a team that was
	// never named funds its runs itself or does not run.
	CredentialAudience CredentialAudience `bson:"credential_audience,omitempty" json:"credential_audience,omitempty"`

	// ProvisionApprovalScope narrows WHICH requests RequireProvisionApproval
	// parks. Empty reads as ProvisionApprovalAll — existing orgs keep the
	// behaviour they have.
	ProvisionApprovalScope ProvisionApprovalScope `bson:"provision_approval_scope,omitempty" json:"provision_approval_scope,omitempty"`
}

// ProvisionApprovalScope says what an org's provisioning approval is FOR.
//
// The gate started as "review every repo a team connects", which is the
// right default for an org that has not decided otherwise. But the question
// an operator usually wants reviewed is narrower and about money: a team
// spending its OWN credentials answers to nobody for what it runs, while a
// team drawing on the org's or the deployment's shared keys is spending
// someone else's budget. `shared_credentials` is that reading.
type ProvisionApprovalScope string

const (
	// ProvisionApprovalAll parks every team-admin provisioning request.
	ProvisionApprovalAll ProvisionApprovalScope = "all"
	// ProvisionApprovalSharedCredentials parks only the requests of teams
	// that bring no credential of their own — the ones whose runs would be
	// funded by the org tier, the pool, or the platform.
	ProvisionApprovalSharedCredentials ProvisionApprovalScope = "shared_credentials"
)

// ValidProvisionApprovalScope reports whether s is assignable.
func ValidProvisionApprovalScope(s ProvisionApprovalScope) bool {
	switch s {
	case ProvisionApprovalAll, ProvisionApprovalSharedCredentials:
		return true
	}
	return false
}

// EffectiveProvisionApprovalScope treats an empty scope (every row written
// before the field existed) as "all".
func (o Org) EffectiveProvisionApprovalScope() ProvisionApprovalScope {
	if o.ProvisionApprovalScope == "" {
		return ProvisionApprovalAll
	}
	return o.ProvisionApprovalScope
}

// CredentialAudience answers one question — may THIS team of the org draw
// on the org's shared LLM credentials? It is the org-tier counterpart of
// credpool.Audience, deliberately narrower: the pool lends across tenants
// (hence its orgs/contributors dials), an org lends only inside itself, so
// naming teams and "all of them" is the whole vocabulary.
//
// The zero value admits nobody. That asymmetry with the pool is the point:
// a pool's zero value serves its owning org because a donor pledged it to
// their own people, while an org key exists precisely so that SOME teams
// spend it and others do not.
type CredentialAudience struct {
	// Teams is an explicit allow-list of team ids within the org.
	Teams []string `bson:"teams,omitempty" json:"teams,omitempty"`
	// AllTeams admits every team of the org, including ones created later.
	// The setting a single-tenant org wants; the one a governed org grants
	// team by team instead.
	AllTeams bool `bson:"all_teams,omitempty" json:"all_teams,omitempty"`
}

// Allows reports whether teamID may spend the org's shared credentials.
func (a CredentialAudience) Allows(teamID string) bool {
	if teamID == "" {
		return false
	}
	if a.AllTeams {
		return true
	}
	for _, id := range a.Teams {
		if id == teamID {
			return true
		}
	}
	return false
}

// Empty reports whether the audience admits nobody — the zero value, and
// the state in which reading the org's credentials at all is pointless.
func (a CredentialAudience) Empty() bool { return !a.AllTeams && len(a.Teams) == 0 }

// EffectiveStatus treats an empty status (legacy rows) as active.
func (o Org) EffectiveStatus() TeamStatus {
	if o.Status == "" {
		return TeamStatusActive
	}
	return o.Status
}

// Suspended reports whether the org is blocked from normal use — true for
// an explicit suspension AND for a pending-deletion org (soft-deleted, awaiting
// purge), so every gate that blocks on suspension also blocks the latter.
func (o Org) Suspended() bool {
	s := o.EffectiveStatus()
	return s == TeamStatusSuspended || s == TeamStatusPendingDeletion
}

// PendingDeletion reports whether the org is soft-deleted and awaiting purge.
func (o Org) PendingDeletion() bool { return o.EffectiveStatus() == TeamStatusPendingDeletion }

// CanLaunch reports whether the org may launch new runs — false when
// suspended, read-only, or pending deletion.
func (o Org) CanLaunch() bool {
	switch o.EffectiveStatus() {
	case TeamStatusSuspended, TeamStatusReadOnly, TeamStatusPendingDeletion:
		return false
	default:
		return true
	}
}

// OrgMembership glues a user to an org with an org-level role. It is
// the billing/SSO identity: you must be an org member to be granted a
// team within it (see Membership). A user can be an org member with
// zero team grants.
type OrgMembership struct {
	UserID   string    `bson:"user_id" json:"user_id"`
	OrgID    string    `bson:"org_id" json:"org_id"`
	Role     OrgRole   `bson:"role" json:"role"`
	Source   string    `bson:"source,omitempty" json:"source,omitempty"`
	JoinedAt time.Time `bson:"joined_at" json:"joined_at"`
}

// Membership glues a user to a team with a role.
type Membership struct {
	UserID    string    `bson:"user_id" json:"user_id"`
	TeamID    string    `bson:"team_id" json:"team_id"`
	Role      Role      `bson:"role" json:"role"`
	InvitedBy string    `bson:"invited_by,omitempty" json:"invited_by,omitempty"`
	JoinedAt  time.Time `bson:"joined_at" json:"joined_at"`
	// Source records how the membership was created, so SSO-minted memberships
	// can be re-evaluated/revoked on a later login without disturbing
	// human-created ones. Empty = legacy/manual/invitation — NEVER auto-revoked.
	Source string `bson:"source,omitempty" json:"source,omitempty"`
}

// Membership provenance values for Membership.Source.
const (
	MembershipSourceGitHubSSO = "github_sso"
	MembershipSourceOIDCSSO   = "oidc_sso"
)

// Invitation is a pending offer to join a team. The token surfaced
// in the email is hashed in TokenHash; we never store the plaintext.
type Invitation struct {
	ID     string `bson:"_id" json:"id"`
	TeamID string `bson:"team_id" json:"team_id"`
	Email  string `bson:"email" json:"email"`
	Role   Role   `bson:"role" json:"role"`
	// OrgRole is the org membership accepting the invitation writes in the
	// team's parent org, decided apart from Role: a team invitation names
	// member, an org invitation the role its minter chose. Read it through
	// OrgRoleOnAccept, which also answers the rows minted before it existed.
	OrgRole OrgRole `bson:"org_role,omitempty" json:"org_role,omitempty"`
	// MintedWith is the id of the personal access token that minted the
	// invitation (delivered by email only — ADR-174), empty for one a session
	// minted. Accepting it requires that token to still stand: a revoked or
	// expired token, or a disabled account, ends what it sent.
	MintedWith string     `bson:"minted_with,omitempty" json:"minted_with,omitempty"`
	TokenHash  string     `bson:"token_hash" json:"-"`
	InvitedBy  string     `bson:"invited_by" json:"invited_by"`
	CreatedAt  time.Time  `bson:"created_at" json:"created_at"`
	ExpiresAt  time.Time  `bson:"expires_at" json:"expires_at"`
	AcceptedAt *time.Time `bson:"accepted_at,omitempty" json:"accepted_at,omitempty"`
	AcceptedBy string     `bson:"accepted_by,omitempty" json:"accepted_by,omitempty"`
}

// AddressedTo reports whether addr is the address this invitation was minted
// for. Only Email is normalized here: addr arrives normalized — a User row
// carries it that way (CreateUser and UpdateUser normalize it in both
// stores) and Register normalizes what a caller typed — while an Invitation
// row carries whatever its writer left, since neither store normalizes it.
// Both accept paths gate on this, and the off-boarding's sweep selects the
// invitations to revoke with it: an invitation the sweep leaves behind is one
// an account can still accept, so the two must read the same address the
// same way.
func (i Invitation) AddressedTo(addr string) bool {
	return NormalizeEmail(i.Email) == addr
}

// OrgRoleOnAccept is the org membership accepting this invitation writes
// (InvitationOrgRole): what the accept paths mirror up, and what every cap,
// confirmation and sweep measures an invitation's org reach by.
func (i Invitation) OrgRoleOnAccept() OrgRole {
	return InvitationOrgRole(i.Role, i.OrgRole)
}

// OIDCLink binds a User to an external IdP identity. Composite key
// is (Provider, ProviderUserID); the linked user is the lookup
// target. A user can own multiple links (Google + GitHub).
type OIDCLink struct {
	Provider       string    `bson:"provider" json:"provider"`
	ProviderUserID string    `bson:"provider_user_id" json:"provider_user_id"`
	UserID         string    `bson:"user_id" json:"user_id"`
	Email          string    `bson:"email,omitempty" json:"email,omitempty"`
	CreatedAt      time.Time `bson:"created_at" json:"created_at"`
	// SessionLineage is the lineage of the signed-in session that linked
	// the identity from the account settings; empty for a link an SSO
	// sign-in wrote itself (the account's sign-up through the IdP, its first
	// SSO sign-in) and for a link written before links recorded it.
	// DeleteSessionOIDCLinks selects on it.
	SessionLineage string `bson:"session_lineage,omitempty" json:"session_lineage,omitempty"`
}

// Sentinel errors returned by every Store implementation. Handlers
// translate these to HTTP status codes (Not Found → 404, Conflict
// → 409, etc.) without leaking internals.
var (
	ErrNotFound          = errors.New("identity: not found")
	ErrEmailAlreadyTaken = errors.New("identity: email already taken")
	ErrSlugAlreadyTaken  = errors.New("identity: team slug already taken")
	// ErrRunnerPoolHeld is the one-team-per-pool invariant (#2029 D13)
	// rejecting a mapping at write time — the partial unique index on
	// teams.runner_pool speaking, or the memory store's own check.
	ErrRunnerPoolHeld      = errors.New("identity: runner pool already held by another team")
	ErrOrgSlugAlreadyTaken = errors.New("identity: org slug already taken")
	ErrInvalidRole         = errors.New("identity: invalid role")
	ErrInvitationUsed      = errors.New("identity: invitation already accepted")
	ErrInvitationExpired   = errors.New("identity: invitation expired")
	// ErrUserStatusChanged is UserPatch.IfNotStatus refusing the write: the
	// row's status is one the caller declared it would not act on. Distinct
	// from ErrNotFound — the account exists, its state moved — so a caller
	// can tell "no such user" from "an admin disabled it under me".
	ErrUserStatusChanged = errors.New("identity: user status no longer admits this write")
	// ErrUserPasswordChanged is UserPatch.IfPasswordHash refusing the write:
	// the row's password hash is no longer the one the caller verified.
	ErrUserPasswordChanged = errors.New("identity: user password changed under this write")
	// ErrUserEmailChanged is UserPatch.IfEmail refusing the write: the row's
	// address is no longer the one the caller read.
	ErrUserEmailChanged = errors.New("identity: user email changed under this write")
	// ErrEmailPatchUnguarded is a UserPatch naming Email without IfEmail: an
	// address change is written over the address it replaces, never blind.
	ErrEmailPatchUnguarded = errors.New("identity: an email change names the address it replaces (IfEmail)")
	// ErrInvalidEmail is an address that does not parse as one bare mailbox.
	ErrInvalidEmail = errors.New("identity: invalid email address")
	// ErrReservedEmail is a store refusing to create an account under
	// ErasedEmailDomain: the domain is the erasure markers', and a row
	// registered there would block the erasure whose marker it takes.
	ErrReservedEmail = errors.New("identity: email domain reserved for erased accounts")
	// ErrErasedStatusReserved is a UserPatch naming UserStatusErased: the
	// status is written by Store.EraseUser alone, with the anonymization it
	// stands for, never as a bare status flip.
	ErrErasedStatusReserved = errors.New("identity: the erased status is written by an erasure only")
)

// NormalizeEmail lower-cases and trims whitespace from an email.
// Used everywhere we read or write emails — the unique index on the
// users collection is on the normalized form.
func NormalizeEmail(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// ValidateEmail answers addr normalized when it is one bare mailbox
// ("a@b.example", no display name, no angle brackets) outside the erasure
// markers' domain: ErrInvalidEmail otherwise, or ErrReservedEmail.
func ValidateEmail(addr string) (string, error) {
	norm := NormalizeEmail(addr)
	parsed, err := mail.ParseAddress(norm)
	if err != nil || parsed.Name != "" || parsed.Address != norm {
		return "", ErrInvalidEmail
	}
	if IsErasedEmail(norm) {
		return "", ErrReservedEmail
	}
	return norm, nil
}

// createdEmailHistory is the EmailHistory a new row is written with: the
// addresses the caller handed, normalized, then the account's own address.
func createdEmailHistory(u User) []string {
	history := make([]string, 0, len(u.EmailHistory)+1)
	for _, a := range u.EmailHistory {
		history = addEmailHistory(history, NormalizeEmail(a))
	}
	return addEmailHistory(history, NormalizeEmail(u.Email))
}

// addEmailHistory answers history with each of addrs appended once, in
// order: the `$addToSet` with `$each` the Mongo twin writes.
func addEmailHistory(history []string, addrs ...string) []string {
	out := slices.Clone(history)
	for _, a := range addrs {
		if !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out
}

// SlugifyTeamName produces a URL-safe slug from a team name. We
// don't try to be exhaustive (no Unicode normalization) because the
// slug is also editable directly via the API; the API returns 409
// on collision and the operator picks another.
func SlugifyTeamName(name string) string {
	out := make([]rune, 0, len(name))
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case r >= 'a' && r <= 'z':
			out = append(out, r)
			prevDash = false
		case r >= '0' && r <= '9':
			out = append(out, r)
			prevDash = false
		case r == '-' || r == '_' || r == ' ':
			if !prevDash && len(out) > 0 {
				out = append(out, '-')
				prevDash = true
			}
		}
	}
	for len(out) > 0 && out[len(out)-1] == '-' {
		out = out[:len(out)-1]
	}
	return string(out)
}

// UserPatch is a PARTIAL user update: only the non-nil fields are written.
//
// It exists because UpdateUser replaces the whole document, which makes every
// "read, change a field, write back" authentication path a lost-update race
// against every other one — and against the super-admin console. The
// dangerous directions were measured: an admin-initiated password reset
// carries the Status it read, so resetting an account another admin disabled
// in between REVIVES it to pending_password_change and hands out a usable
// temporary password; a login persisting a default team carries IsSuperAdmin
// and PasswordHash, so an ordinary click re-grants a platform privilege just
// revoked and restores a credential just rotated. Same class as TeamPatch's.
//
// A writer names the fields it OWNS. The login paths own LastLoginAt and the
// lockout pair, the team switch owns the defaults, the console owns the
// status and the privilege flag — nothing else travels with them.
type UserPatch struct {
	Name          *string
	PasswordHash  *string
	Status        *UserStatus
	IsSuperAdmin  *bool
	DefaultTeamID *string
	DefaultOrgID  *string
	// GitHubOrgs, when non-nil, replaces the whole list; pointing at an
	// empty slice clears it (nil = leave untouched).
	GitHubOrgs *[]string
	// LastLoginAt, when non-nil, stamps a successful login. There is no
	// clear direction: no writer un-logs a login.
	LastLoginAt *time.Time
	// Lockout, when non-nil, writes the brute-force pair as ONE fact:
	// FailedLogins and LockedUntil move together or not at all — a counter
	// written without the deadline it produced is a half-landed lockout.
	Lockout *UserLockout
	// IfNotStatus is the patch's PRECONDITION, evaluated atomically with the
	// write by both stores: a row whose status is one of these is left
	// untouched and the call returns ErrUserStatusChanged. It is what makes
	// a credential or status write refuse a snapshot an admin has disabled
	// since — re-reading before the write cannot, it only moves the window.
	IfNotStatus []UserStatus
	// IfPasswordHash, when non-nil, is a second precondition evaluated with
	// the write: the row's password hash must still equal it, or the row is
	// left untouched and the call returns ErrUserPasswordChanged. A login
	// stamps under the hash it verified, so a sign-in whose password was
	// replaced while it was being checked is refused rather than recorded.
	IfPasswordHash *string
	// Email, when non-nil, moves the account to this address (normalized by
	// the store) and adds both it and the address it replaces (IfEmail) to
	// EmailHistory. It requires IfEmail (ErrEmailPatchUnguarded). An address
	// another account holds, now or in its history, answers
	// ErrEmailAlreadyTaken; the erasure markers' domain, ErrReservedEmail.
	Email *string
	// IfEmail, when non-nil, is a precondition evaluated with the write: the
	// row's address must still equal it, or the row is left untouched and the
	// call returns ErrUserEmailChanged. It is what keeps two address changes
	// from both landing, each over a history the other no longer matches.
	IfEmail *string
}

// UserLockout is the brute-force lockout pair UserPatch.Lockout writes
// together. The zero value clears the lock: no failures, no deadline.
type UserLockout struct {
	FailedLogins int
	LockedUntil  *time.Time
}

// Empty reports whether the patch names no field to write. A precondition is
// not a field: an empty patch carrying one is still answered by the stores,
// which must never report success on a status the caller refused.
func (p UserPatch) Empty() bool {
	return p.Name == nil && p.PasswordHash == nil && p.Status == nil && p.IsSuperAdmin == nil &&
		p.DefaultTeamID == nil && p.DefaultOrgID == nil && p.GitHubOrgs == nil &&
		p.LastLoginAt == nil && p.Lockout == nil && p.Email == nil
}

// refusedStatuses lists every status the patch does not write over: the ones
// it names (IfNotStatus) and, always, UserStatusErased — an erased row is a
// pseudonym no patch reaches, whichever writer sends it, so a re-enable, a
// bootstrap reconcile or a sign-in racing an erasure cannot revive it.
func (p UserPatch) refusedStatuses() []UserStatus {
	out := slices.Clone(p.IfNotStatus)
	if !slices.Contains(out, UserStatusErased) {
		out = append(out, UserStatusErased)
	}
	return out
}

// statusRefused reports whether status is one the patch does not write
// over — the memory store's reading of the precondition. Mongo spells the
// same thing as a `$nin` arm of the update filter; the patch conformance
// suite runs against both so the two cannot drift.
func (p UserPatch) statusRefused(status UserStatus) bool {
	return slices.Contains(p.refusedStatuses(), status)
}

// validate refuses a patch no store may write whatever the row: one that
// sets UserStatusErased, which Store.EraseUser alone writes, together with
// the anonymization it stands for; one that moves the address blind (no
// IfEmail) or into the erasure markers' domain.
func (p UserPatch) validate() error {
	if p.Status != nil && *p.Status == UserStatusErased {
		return ErrErasedStatusReserved
	}
	if p.Email != nil {
		if p.IfEmail == nil {
			return ErrEmailPatchUnguarded
		}
		if IsErasedEmail(*p.Email) {
			return ErrReservedEmail
		}
	}
	return nil
}

// newEmail is the normalized address an Email patch writes, and the one
// it replaces; ok is false when the patch moves no address.
func (p UserPatch) newEmail() (to, from string, ok bool) {
	if p.Email == nil {
		return "", "", false
	}
	return NormalizeEmail(*p.Email), NormalizeEmail(*p.IfEmail), true
}

// precondition is the refusal the patch's preconditions give the row u: nil
// when u admits the write. The status arm is read first, as both twins do.
func (p UserPatch) precondition(u User) error {
	if p.statusRefused(u.Status) {
		return ErrUserStatusChanged
	}
	if p.IfPasswordHash != nil && u.PasswordHash != *p.IfPasswordHash {
		return ErrUserPasswordChanged
	}
	if p.IfEmail != nil && u.Email != NormalizeEmail(*p.IfEmail) {
		return ErrUserEmailChanged
	}
	return nil
}

// TeamPatch is a PARTIAL team update: only the non-nil fields are written.
//
// It exists because UpdateTeam replaces the whole document, which makes
// every "read, change one field, write back" handler a lost-update race
// against every other one. The dangerous direction was measured: a rename
// carries the Status it read, so renaming a team that another admin
// suspended in between silently RESUMES it — a governance action undone by
// an unrelated edit. Same class as the run store's missing CAS.
//
// Status carries the suspension trio with it deliberately: they are one
// fact, and letting a caller write them apart is how a resumed team keeps
// a SuspendedAt nobody notices.
type TeamPatch struct {
	Name *string
	Slug *string
	// OrgID, when non-nil, relinks the team to an org (or, pointing at "",
	// unlinks it — the reverse-migration path).
	OrgID *string
	// Status, when non-nil, sets the lifecycle status AND derives the
	// suspension trio from it: stamped when suspending, cleared otherwise.
	Status        *TeamStatus
	SuspendedBy   string
	SuspendReason string
	// RunnerPool, when non-nil, sets (or, pointing at "", clears) the
	// team's sovereign runner pool. A pointer, not a value: "" is a
	// meaningful write (unmap) and must be distinguishable from "leave
	// untouched".
	RunnerPool *string
	// LLMFallback, when non-nil, sets (or, pointing at "", resets to the
	// platform default) the team's credential-fallback policy. Same pointer
	// rule as RunnerPool: "" is a meaningful write.
	LLMFallback *string
	// RunVisibility, when non-nil, sets (or, pointing at "", resets to
	// team-private) the run visibility axis (ADR-148). Same pointer rule
	// as RunnerPool: "" is a meaningful write.
	RunVisibility *string
	// MaxConcurrentRuns / LaunchRatePerMin / MonthlyRunQuota /
	// MonthlyCostCapUSD, when non-nil, set the team's limits (nil =
	// untouched; the caps route is the writer).
	MaxConcurrentRuns *int
	LaunchRatePerMin  *int
	MonthlyRunQuota   *int
	MonthlyCostCapUSD *float64
	// MaxConcurrentRunsOverride / LaunchRatePerMinOverride, when non-nil,
	// set the platform's override of the executor caps (nil = untouched;
	// the super-admin caps-override route is the writer).
	MaxConcurrentRunsOverride *int
	LaunchRatePerMinOverride  *int
}

// Empty reports whether the patch would write nothing.
func (p TeamPatch) Empty() bool {
	return p.Name == nil && p.Slug == nil && p.OrgID == nil && p.Status == nil &&
		p.RunnerPool == nil && p.LLMFallback == nil && p.RunVisibility == nil &&
		p.MaxConcurrentRuns == nil && p.LaunchRatePerMin == nil &&
		p.MonthlyRunQuota == nil && p.MonthlyCostCapUSD == nil &&
		p.MaxConcurrentRunsOverride == nil && p.LaunchRatePerMinOverride == nil
}

// OrgPatch is TeamPatch's org-level twin, for the same reason: the org
// settings, the credential audience and the super-admin plan fields are
// three independent editors of one document.
type OrgPatch struct {
	Name                     *string
	Slug                     *string
	RequireProvisionApproval *bool
	ProvisionApprovalScope   *ProvisionApprovalScope
	CredentialAudience       *CredentialAudience
}

// Empty reports whether the patch would write nothing.
func (p OrgPatch) Empty() bool {
	return p.Name == nil && p.Slug == nil && p.RequireProvisionApproval == nil &&
		p.ProvisionApprovalScope == nil && p.CredentialAudience == nil
}

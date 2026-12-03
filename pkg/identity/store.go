package identity

import (
	"context"
	"time"
)

// Store is the persistence interface for the identity domain. The
// Mongo implementation lives in mongo.go; an in-memory variant in
// memory.go powers other packages' unit tests without a live DB.
//
// All methods accept a context. Operations that hit the network must
// respect the context's deadline.
type Store interface {
	// Users
	CreateUser(ctx context.Context, u User) (User, error)
	GetUser(ctx context.Context, id string) (User, error)
	GetUserByEmail(ctx context.Context, email string) (User, error)
	// GetUserHoldingEmail returns the account that holds email, as its
	// current address or in its EmailHistory (ErrNotFound when none does):
	// the address-change paths' read of what the unique indexes would
	// refuse at the write. Sign-in reads GetUserByEmail, never this.
	GetUserHoldingEmail(ctx context.Context, email string) (User, error)
	// GetUsersByIDs returns the users matching ids, keyed by id. An id
	// with no matching user is simply absent from the result — the bulk
	// analogue of a per-id GetUser ErrNotFound — so callers resolving a
	// reference list (member rosters, org trees) issue one query instead
	// of a Get per row.
	// A completed read containing corrupt rows returns the readable rows
	// together with *BulkDecodeError. Other errors return no partial result.
	GetUsersByIDs(ctx context.Context, ids []string) (map[string]User, error)
	// UpdateUser replaces the WHOLE user document. Every production writer
	// is a PatchUser (TestUpdateUserHasNoProductionCallers keeps it that
	// way): a whole-row write from a stale read reverts a status, a
	// privilege flag or a password hash its snapshot predates.
	UpdateUser(ctx context.Context, u User) error
	// PatchUser writes ONLY the fields a patch names, under the precondition
	// it names, and returns the row as it stands after the write. It is
	// PatchTeam's user twin, with one addition: UserPatch.IfNotStatus is
	// applied atomically with the write, so a recovery or login path can
	// refuse to act on an account a deactivation reached first
	// (ErrUserStatusChanged) instead of silently reviving it.
	PatchUser(ctx context.Context, id string, p UserPatch) (User, error)
	// ListUsers returns a page of users, oldest first. A zero UserFilter
	// lists everyone; see UserFilter for what a non-empty Query selects.
	ListUsers(ctx context.Context, f UserFilter) ([]User, error)
	UserCount(ctx context.Context) (int64, error)
	// MarkUserErased sets the row's status to erased and nothing else — the
	// address stays — and returns the row as it stands after. It is the
	// first write of an account erasure (auth.Service.EraseUser): from it
	// on, no sign-in of any kind opens on the account and no patch reaches
	// it, while the erasure still has the address to match the invitations
	// and audit rows on. A row already erased is answered unchanged; a
	// missing row is ErrNotFound.
	MarkUserErased(ctx context.Context, id string) (User, error)
	// EraseUser anonymizes the user row in ONE write and returns it as it
	// stands after: status erased, email replaced with ErasedEmail(id),
	// name, password hash, GitHub orgs, default team and org, lockout and
	// last sign-in cleared, the super-admin flag withdrawn; the id, the
	// creation instant and the updated_at stamp stay. It is the identity
	// half of an account erasure (auth.Service.EraseUser runs the rest:
	// links, memberships, invitations, sessions). A row already carrying
	// its marker is answered unchanged, whether MarkUserErased ran before
	// or not; a missing row is ErrNotFound. The status is terminal:
	// MarkUserErased and EraseUser are its only writers.
	EraseUser(ctx context.Context, id string) (User, error)

	// Orgs
	CreateOrg(ctx context.Context, o Org) (Org, error)
	GetOrg(ctx context.Context, id string) (Org, error)
	GetOrgBySlug(ctx context.Context, slug string) (Org, error)
	// GetOrgsByIDs returns the orgs matching ids, keyed by id; missing
	// ids are absent from the result (see GetUsersByIDs).
	GetOrgsByIDs(ctx context.Context, ids []string) (map[string]Org, error)
	UpdateOrg(ctx context.Context, o Org) error
	// PatchOrg is PatchTeam's org twin — see its contract.
	PatchOrg(ctx context.Context, id string, p OrgPatch) (Org, error)
	// DeleteOrg removes an org. Orgs are never deleted in normal
	// operation; this exists for the teams→orgs backfill's --reverse path.
	DeleteOrg(ctx context.Context, id string) error
	// ListOrgs returns all orgs (super-admin console), oldest first,
	// offset/limit paginated.
	ListOrgs(ctx context.Context, page Page) ([]Org, error)
	// ListOrgsPendingPurge returns orgs soft-deleted (Status ==
	// pending_deletion) whose PurgeAfter is at or before `before` — the
	// nightly purge sweeper's work list.
	ListOrgsPendingPurge(ctx context.Context, before time.Time) ([]Org, error)

	// Teams
	CreateTeam(ctx context.Context, t Team) (Team, error)
	GetTeam(ctx context.Context, id string) (Team, error)
	GetTeamBySlug(ctx context.Context, slug string) (Team, error)
	// GetTeamByRunnerPool returns the team currently mapped to pool, or
	// ErrNotFound when no team holds it — the one-team-per-pool
	// invariant's own accessor (#2029 D13). Only meaningful for a
	// non-empty pool: an empty mapping is "unmapped", not a pool.
	GetTeamByRunnerPool(ctx context.Context, pool string) (Team, error)
	// GetTeamsByIDs returns the teams matching ids, keyed by id; missing
	// ids are absent from the result (see GetUsersByIDs).
	GetTeamsByIDs(ctx context.Context, ids []string) (map[string]Team, error)
	UpdateTeam(ctx context.Context, t Team) error
	// PatchTeam writes ONLY the fields a patch names, and returns the row as
	// it stands after the write. Prefer it over UpdateTeam in any handler
	// that changes a subset: UpdateTeam replaces the whole document, so two
	// concurrent editors of different fields silently undo each other.
	PatchTeam(ctx context.Context, id string, p TeamPatch) (Team, error)
	// DeleteTeam removes a team. Like DeleteOrg this is not part of
	// normal operation; it backs super-admin org deletion (cascade) and
	// the teams→orgs backfill reversal. Team-scoped resources in other
	// stores (runs, board, forge connections) are not purged here.
	DeleteTeam(ctx context.Context, id string) error
	// ListTeams returns all teams (super-admin org console), oldest
	// first, offset/limit paginated.
	ListTeams(ctx context.Context, page Page) ([]Team, error)
	// ListTeamsByOrg returns every team belonging to one org.
	ListTeamsByOrg(ctx context.Context, orgID string) ([]Team, error)

	// Org memberships
	UpsertOrgMembership(ctx context.Context, m OrgMembership) error
	GetOrgMembership(ctx context.Context, userID, orgID string) (OrgMembership, error)
	DeleteOrgMembership(ctx context.Context, userID, orgID string) error
	ListOrgMembershipsByUser(ctx context.Context, userID string) ([]OrgMembership, error)
	ListOrgMembershipsByOrg(ctx context.Context, orgID string) ([]OrgMembership, error)

	// Memberships
	UpsertMembership(ctx context.Context, m Membership) error
	GetMembership(ctx context.Context, userID, teamID string) (Membership, error)
	DeleteMembership(ctx context.Context, userID, teamID string) error
	ListMembershipsByUser(ctx context.Context, userID string) ([]Membership, error)
	ListMembershipsByTeam(ctx context.Context, teamID string) ([]Membership, error)

	// Invitations
	CreateInvitation(ctx context.Context, inv Invitation) error
	GetInvitation(ctx context.Context, id string) (Invitation, error)
	GetInvitationByTokenHash(ctx context.Context, tokenHash string) (Invitation, error)
	UpdateInvitation(ctx context.Context, inv Invitation) error
	DeleteInvitation(ctx context.Context, id string) error
	ListInvitationsByTeam(ctx context.Context, teamID string) ([]Invitation, error)
	// DeleteInvitationsByEmail removes every invitation addressed to email
	// (Invitation.AddressedTo), in every team, and answers how many it
	// removed. An account's erasure calls it with the address the row
	// carried, before the row loses it.
	DeleteInvitationsByEmail(ctx context.Context, email string) (int64, error)
	// DeleteInvitationsByInviter removes every invitation userID created
	// (Invitation.InvitedBy), in every team, and answers how many it
	// removed: an erased account's pending invitations would still seat
	// their invitees, since accepting one a session minted reads nothing of
	// its creator (one a personal access token emailed reads that token's
	// standing — Invitation.MintedWith).
	DeleteInvitationsByInviter(ctx context.Context, userID string) (int64, error)
	// ListPendingInvitationsMintedWith answers every not-yet-accepted
	// invitation the personal access token credentialID minted
	// (Invitation.MintedWith), in every team: what revoking that token ends.
	ListPendingInvitationsMintedWith(ctx context.Context, credentialID string) ([]Invitation, error)

	// OIDC links
	UpsertOIDCLink(ctx context.Context, link OIDCLink) error
	GetOIDCLink(ctx context.Context, provider, providerUserID string) (OIDCLink, error)
	ListOIDCLinksByUser(ctx context.Context, userID string) ([]OIDCLink, error)
	DeleteOIDCLink(ctx context.Context, provider, providerUserID string) error
	// DeleteSessionOIDCLinks deletes the links of userID a signed-in session
	// wrote (OIDCLink.SessionLineage): every one when lineageID is empty,
	// only that lineage's otherwise. A link an SSO sign-in wrote itself is
	// never selected. It answers how many it deleted.
	DeleteSessionOIDCLinks(ctx context.Context, userID, lineageID string) (int64, error)
}

// Page is a simple offset/limit cursor used by list endpoints.
// Limit==0 falls back to the per-method default.
type Page struct {
	Offset int
	Limit  int
}

// AllTeams reads pages of allTeamsPageSize teams, each overlapping the
// previous one by allTeamsOverlap.
const (
	allTeamsPageSize = 500
	allTeamsOverlap  = 250
)

// AllTeams walks every team, oldest first (created_at, then id — the total
// order both stores page by): a caller that must see EVERY team — a sweep,
// a guard refusing a delete while any team binds the thing — cannot stop at
// one bounded page. Offset pages over a collection that changes mid-walk
// shift: a team deleted ahead of the cursor moves every later team back one
// row. Consecutive pages therefore overlap (the repeats are dropped), so a
// team that existed when the walk started is missed only when more than
// allTeamsOverlap earlier teams are deleted between two page reads; a team
// created mid-walk is read only if it sorts at or past the next page's
// first row. On an error the teams read so far come back with it.
func AllTeams(ctx context.Context, st interface {
	ListTeams(context.Context, Page) ([]Team, error)
}) ([]Team, error) {
	var out []Team
	seen := map[string]bool{}
	for offset := 0; ; offset += allTeamsPageSize - allTeamsOverlap {
		page, err := st.ListTeams(ctx, Page{Offset: offset, Limit: allTeamsPageSize})
		if err != nil {
			return out, err
		}
		for _, t := range page {
			if !seen[t.ID] {
				seen[t.ID] = true
				out = append(out, t)
			}
		}
		if len(page) < allTeamsPageSize {
			return out, nil
		}
	}
}

// UserFilter narrows a ListUsers page. The zero value selects every
// user, which is what the method meant before a filter existed.
type UserFilter struct {
	Page
	// Query selects the users whose normalized email STARTS WITH it, plus
	// the single user whose id equals it. Empty matches everyone.
	//
	// A prefix and not a substring, deliberately: the users collection
	// carries a unique index on `email` (MongoStore.EnsureIndexes), which
	// an anchored match uses and a substring match cannot — an admin
	// console's search box would collection-scan on every keystroke. An
	// operator who knows only the middle of an address pages instead.
	Query string
}

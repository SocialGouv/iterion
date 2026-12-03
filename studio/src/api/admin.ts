// Super-admin user console — REST client. Mirrors auth_routes.go's
// /api/admin/users handlers.

import { FeatureUnavailableError, guard404, request } from "./client";
import type { OrgRole, Role, UserStatus, UserView } from "./auth";

export { FeatureUnavailableError };

export interface AdminUsersResponse {
  users: UserView[];
  offset: number;
  limit: number;
  query?: string;
}

export interface AdminListUsersQuery {
  offset?: number;
  limit?: number;
  // Matches a normalized email PREFIX, or an exact user id. Not a
  // substring: the server's match is anchored so it rides the unique
  // index on email.
  q?: string;
}

// ---- One account's file (GET /api/admin/users/{id}) ----

export interface AdminUserOrgView {
  org_id: string;
  org_name?: string;
  org_slug?: string;
  // The org's own lifecycle state. A suspended org denies every launch
  // inside it, which is the first alternative answer to "why does this
  // account see nothing?" — and one a roster of memberships cannot express.
  status?: string;
  purge_after?: string;
  role: OrgRole;
  personal?: boolean;
  joined_at?: string;
}

export interface AdminUserTeamView {
  team_id: string;
  team_name?: string;
  team_slug?: string;
  org_id?: string;
  org_name?: string;
  // The PARENT's state. `status` below is team-local, so a team reads
  // `active` inside a suspended org while launching nothing.
  org_status?: string;
  role: Role;
  status?: string;
  personal?: boolean;
  joined_at?: string;
  // A team grant with no matching org membership — the fact, whatever the
  // role. For a role that is mirrored up to one the invariant says it cannot
  // happen, and this is the row to act on; `off_ladder` says when the
  // missing boundary is the sanctioned state instead.
  orphan_grant?: boolean;
  // The grant's role is mirrored up to no org membership at all
  // (config_editor): on its own an ordinary grant, next to `orphan_grant`
  // the reason the boundary is missing.
  off_ladder?: boolean;
  // A grant whose team row is gone — a different drift, kept apart so the
  // console names the one it actually found.
  missing_team?: boolean;
}

export interface AdminUserSSOLinkView {
  provider: string;
  subject: string;
  email?: string;
  created_at?: string;
}

export interface AdminUserDetail {
  user: UserView;
  // Whether a password sign-in is possible at all. With sso_links empty
  // too, the account has no way in — which is the shape a GitHub login
  // provisioned outside the SSO allow-list ends up with.
  has_password: boolean;
  orgs: AdminUserOrgView[];
  teams: AdminUserTeamView[];
  sso_links: AdminUserSSOLinkView[];
}

export function getAdminUser(userID: string): Promise<AdminUserDetail> {
  return guard404("admin-users", () =>
    request<AdminUserDetail>(`/admin/users/${encodeURIComponent(userID)}`),
  );
}

export interface AdminUpdateUserInput {
  status?: UserStatus;
  is_super_admin?: boolean;
  name?: string;
  // email moves the account's address at once (no confirmation link); the
  // server notifies both the old and the new address.
  email?: string;
}

export function listAdminUsers(q: AdminListUsersQuery = {}): Promise<AdminUsersResponse> {
  const sp = new URLSearchParams();
  if (q.offset && q.offset > 0) sp.set("offset", String(q.offset));
  if (q.limit && q.limit > 0) sp.set("limit", String(q.limit));
  if (q.q && q.q.trim() !== "") sp.set("q", q.q.trim());
  const s = sp.toString();
  return guard404("admin-users", () =>
    request<AdminUsersResponse>(`/admin/users${s ? `?${s}` : ""}`),
  );
}

export function updateAdminUser(
  userID: string,
  input: AdminUpdateUserInput,
): Promise<UserView> {
  return guard404("admin-users", () =>
    request<UserView>(`/admin/users/${encodeURIComponent(userID)}`, {
      method: "PATCH",
      body: JSON.stringify(input),
    }),
  );
}

// Mints a one-shot temporary password for a locked-out account (shown
// once); the user's next sign-in goes through the forced-rotation flow
// with it. Super-admin only.
export function resetAdminUserPassword(
  userID: string,
): Promise<{ temp_password: string }> {
  return guard404("admin-users", () =>
    request<{ temp_password: string }>(
      `/admin/users/${encodeURIComponent(userID)}/reset-password`,
      { method: "POST" },
    ),
  );
}

// ---- Erasure by anonymization (POST /api/admin/users/{id}/erase) ----

export interface AdminEraseUserResponse {
  user: UserView;
  // The account was erased before this call, which swept what an
  // interrupted erasure may have left and changed nothing else.
  already_erased: boolean;
  sessions_deleted: number;
  personal_access_tokens_revoked: number;
  sso_links_removed: number;
  memberships_removed: number;
  org_memberships_removed: number;
  invitations_removed: number;
  push_subscriptions_removed: number;
  // The person's own subscription credentials (forfaits), pool pledges,
  // user-scoped API keys and secrets deleted.
  oauth_credentials_removed: number;
  pool_pledges_removed: number;
  api_keys_removed: number;
  secrets_removed: number;
  // Run notes whose author (the address) now names the account's id.
  run_notes_reattributed: number;
  // Config-share edits of the account stripped of IP and user agent.
  config_share_deliveries_scrubbed: number;
  audit_events_scrubbed: number;
  personal_orgs_marked_for_purge?: string[];
}

// Erases an account by anonymization: the row keeps its id as a pseudonym
// under a marker address; name, password, SSO links, memberships,
// invitations, sessions, tokens, push subscriptions and the person's own
// credentials go, run notes name the id, and the audit rows naming the
// account lose its address (and its IP and user agent where it acted). The
// server refuses the caller's own account (422 self_erasure) and the last
// owner of a shared org (409 last_org_owner). Super-admin only; idempotent.
export function eraseAdminUser(userID: string): Promise<AdminEraseUserResponse> {
  return guard404("admin-users", () =>
    request<AdminEraseUserResponse>(`/admin/users/${encodeURIComponent(userID)}/erase`, {
      method: "POST",
    }),
  );
}

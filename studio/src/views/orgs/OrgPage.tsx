import { errorMessage } from "@/lib/errorHints";
import { formatDateTime } from "@/lib/format";
import { useEffect, useId, useMemo, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useLocation, useParams, useSearch } from "wouter";

import { hasOrgRole, useAuth } from "@/auth/AuthContext";
import { Button } from "@/components/ui/Button";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Input } from "@/components/ui/Input";
import { Select } from "@/components/ui/Select";
import { Spinner } from "@/components/ui/Spinner";
import { Table, THead, Th, TBody, Tr, Td } from "@/components/ui/Table";
import { Tabs } from "@/components/ui/Tabs";
import { useConfirm } from "@/hooks/useConfirm";
import { useDebounce } from "@/hooks/useDebounce";
import { useOrgSubject } from "@/hooks/useTenantSubject";
import { useHeaderSlot } from "@/components/shared/useHeaderSlot";
import InviteLinkPanel from "@/components/shared/InviteLinkPanel";
import { AddExistingMemberPanel } from "@/components/shared/AddExistingMemberPanel";
import PanelLoading from "@/components/shared/PanelLoading";
import { RoleSelect } from "@/components/shared/RoleSelect";
import { TEAM_ROLES, confirmOwnerGrant } from "@/lib/roles";
import {
  assignableRoles,
  assignableRolesNote,
  canManageFromRoster,
  canWriteMember,
  invitableOrgRoles,
  invitableRoles,
  reconcileRole,
  roleOptions,
  rosterReadOf,
  type RosterRead,
  type ViewerStanding,
  type WriteScope,
} from "@/lib/roleAuthority";

import {
  type OrgInvitationView,
  type OrgMemberView,
  createOrgInvitation,
  deleteOrgInvitation,
  listOrgInvitations,
  listOrgMembers,
  putOrgMember,
  removeOrgMember,
  updateOrgMemberRole,
} from "@/api/orgMembers";
import { listAdminUsers } from "@/api/admin";
import { type OrgRole } from "@/api/auth";
import { listOrgTeamSummaries } from "@/api/orgGovernance";
import { createOrgTeam } from "@/api/orgs";
import { fmtBytes, fmtUSD, getOrgUsage } from "@/api/usage";
import GovernanceTab from "@/views/orgs/GovernanceTab";
import { UsageReadErrors } from "@/views/orgs/UsageReadErrors";
import PoolSection from "@/views/orgs/PoolSection";
import SSOTab from "@/views/teams/tabs/SSOTab";
import UsageTab from "@/views/teams/tabs/UsageTab";
import AuditTab from "@/views/teams/tabs/AuditTab";

// The roster on this page is the ORG one, so the org ladder alone decides
// its writes — and a refusal may name the member holding the rank it refused,
// whom canManageOrg admits.
const ORG_SCOPE: WriteScope = { kind: "org" };

/**
 * The org role a pending invitation writes when accepted, as the server reads
 * it (identity.Invitation.OrgRoleOnAccept): none for a config editor, the
 * named role, or member for a row that names none.
 */
function invitationOrgRoleLabel(role: string, orgRole: string | undefined): string {
  if (role === "config_editor" || role === "config_curator") return "—";
  return orgRole || "member";
}

type Tab = "members" | "teams" | "sso" | "usage" | "audit" | "billing" | "governance" | "pool";

const TABS: Array<{ id: Tab; label: string }> = [
  { id: "members", label: "Members + invitations" },
  { id: "teams", label: "Teams" },
  { id: "sso", label: "SSO" },
  { id: "usage", label: "Usage" },
  { id: "audit", label: "Audit log" },
  { id: "billing", label: "Plan + quotas" },
  { id: "governance", label: "Governance" },
  { id: "pool", label: "Key pool" },
];

export default function OrgPage() {
  const params = useParams<{ id: string }>();
  const orgID = params.id;
  const { user } = useAuth();
  // Resolved through the shared subject hook rather than out of the
  // caller's own tree: a super-admin who is not a member still gets the
  // page, since every API behind it would answer for them.
  const {
    subject: org,
    loading: orgLoading,
    denied,
    notFound: orgNotFound,
    error: orgError,
  } = useOrgSubject(orgID);
  const search = useSearch();
  const [, navigate] = useLocation();
  const tabFromURL = (s: string): Tab => {
    const t = new URLSearchParams(s).get("tab");
    return TABS.some((x) => x.id === t) ? (t as Tab) : "members";
  };
  const [tab, setTab] = useState<Tab>(() => tabFromURL(search));
  useEffect(() => {
    const t = tabFromURL(search);
    setTab((cur) => (cur === t ? cur : t));
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [search]);
  const selectTab = (t: Tab) => {
    setTab(t);
    navigate(`/orgs/${orgID}?tab=${t}`, { replace: true });
  };

  // An org admin/owner (or a super-admin) may mutate. The role comes from
  // the subject: activeOrgRole describes the ACTIVE org, so for an org
  // reached by URL it would name a different tenant's role.
  const orgRole = (org?.role ?? null) as OrgRole | null;
  const canManage = !!user?.is_super_admin || hasOrgRole(orgRole, "admin");

  useHeaderSlot({
    left: org ? (
      <span className="text-sm font-semibold">
        {org.name}
        <span className="ml-2 text-xs text-fg-muted font-normal">/{org.slug}</span>
      </span>
    ) : (
      <span className="text-sm font-semibold">
        {orgLoading ? "Loading organization…" : "Organization not found"}
      </span>
    ),
    right: org ? (
      <span className="text-xs text-fg-muted">
        Your org role: {orgRole ?? (user?.is_super_admin ? "super-admin" : "—")}
      </span>
    ) : null,
  });

  if (orgLoading) {
    return <PanelLoading label="Loading organization…" />;
  }

  if (!org) {
    // Three different answers, on purpose: a refusal, an absence, and a
    // failure. Reporting an absence or an outage as a refusal tells an
    // operator they lack an access they hold, and buries the real cause.
    return (
      <div className="p-6">
        {orgError ? (
          <InlineBanner tone="danger" layout="inline">
            {orgError}
          </InlineBanner>
        ) : (
          <p className="text-sm text-fg-muted">
            {denied
              ? "You do not have access to this organization."
              : orgNotFound
                ? "This organization does not exist."
                : "This organization could not be loaded."}
          </p>
        )}
      </div>
    );
  }

  return (
    <div className="h-full overflow-auto">
      <div className="max-w-6xl mx-auto p-3 sm:p-6 grid grid-cols-1 sm:grid-cols-[200px_1fr] gap-4 sm:gap-6">
        <Tabs
          variant="pill"
          value={tab}
          onValueChange={(v) => selectTab(v as Tab)}
          items={TABS.map((t) => ({ value: t.id, label: t.label }))}
          listClassName="flex sm:flex-col gap-1 flex-wrap"
          triggerClassName="sm:w-full sm:text-left"
        />

        <main>
          {tab === "members" && (
            <OrgMembers orgID={org.orgID} rankExempt={!!user?.is_super_admin} />
          )}
          {tab === "teams" && <OrgTeams orgID={org.orgID} canManage={canManage} />}
          {tab === "sso" && <SSOTab teamID={org.orgID} canManage={canManage} />}
          {tab === "usage" && <UsageTab orgID={org.orgID} />}
          {tab === "audit" && <AuditTab orgID={org.orgID} canManage={canManage} />}
          {tab === "billing" && <OrgBilling orgID={org.orgID} />}
          {tab === "governance" && <GovernanceTab orgID={org.orgID} canManage={canManage} />}
          {tab === "pool" && <PoolSection scope="org" id={org.orgID} canManage={canManage} />}
        </main>
      </div>
    </div>
  );
}

function OrgMembers({
  orgID,
  rankExempt,
}: {
  orgID: string;
  // rankExempt is the platform admin, who holds no org row for the ladder
  // to place them on and reaches every row. It is the one answer about this
  // viewer the roster cannot give; every other input below is a roster row,
  // the gate included — the identity tree's "may I manage this org" is not
  // read here at all.
  rankExempt: boolean;
}) {
  const { user } = useAuth();
  const queryClient = useQueryClient();
  // The roster is this surface's source of truth twice over: the rows the
  // ladder compares, and the viewer's own standing — the row the server's
  // guard reads. It carries no gate of its own, so the gate can read it.
  const membersQuery = useQuery<OrgMemberView[]>({
    queryKey: ["org-members", orgID],
    queryFn: () => listOrgMembers(orgID),
  });
  const members = membersQuery.data ?? [];
  // The standing the server's guard reads is the viewer's own ROSTER row —
  // the row this table just rendered, refetched by reload() — never the
  // identity tree, which is loaded once at sign-in and no roster write
  // rewrites: reading it made a promotion land on controls that stayed dead,
  // and a self-demotion leave controls the server had started refusing.
  const myRow = members.find((m) => m.user_id === user?.id);
  const viewer: ViewerStanding = {
    platformAdmin: rankExempt,
    // The row, or no standing at all: this roster is whole, so "it carries no
    // row for me" is a standing of none — which is what the server's own
    // readOwnOrgStanding answers there (ErrNotFound is rank 0).
    orgRole: myRow?.role ?? null,
    teamRole: null,
  };
  // How the roster answered — the rows the ladder reads AND the viewer's own
  // standing come from this one read, so a read that has not answered renders
  // no row to decide about; the gate is what it decides, and it fails closed.
  // Classified by the shared helper: in org scope a refusal and a failure are
  // one answer here (neither gives a row, so neither arms the gate), and
  // reading them through the same function is what keeps this page and the
  // team page from calling the same 403 two different states.
  const rosterRead: RosterRead = rosterReadOf({
    present: true,
    error: membersQuery.error,
    loaded: membersQuery.data != null,
  });
  // The gate the server answers with canManageOrg, from that same row. Read
  // from the identity tree it keeps all three failures the ladder moved off
  // it: a promotion the roster already shows renders no control, a
  // self-demotion it already shows leaves controls the server refuses, and a
  // roster with no row for the viewer at all arms the invitation form on this
  // page while every ladder on it refuses every row.
  const canManage = canManageFromRoster({
    scope: ORG_SCOPE,
    platformAdmin: rankExempt,
    org: { read: rosterRead, role: myRow?.role ?? null },
    team: { read: "absent", role: null },
  });
  // The org's teams come from the server, not from the caller's identity
  // tree: an invitation dropdown built from the tree is empty for a
  // super-admin who is not a member — which reads as "this org has no
  // team" rather than as "you were not asked".
  // Only the invite form below reads it, and that form is admin-only —
  // the sibling invitations query carries the same guard for the same
  // reason (the endpoint answers a plain member, so nothing would surface
  // the wasted call).
  const orgTeamsQuery = useQuery({
    queryKey: ["org-team-summaries", orgID],
    queryFn: () => listOrgTeamSummaries(orgID),
    enabled: canManage,
    staleTime: 30_000,
  });
  const orgTeams = orgTeamsQuery.data ?? [];
  // Invitations are admin-only server-side — don't fire the doomed request
  // for a plain member (the manual fetch resolved [] in that case).
  const invitationsQuery = useQuery<OrgInvitationView[]>({
    queryKey: ["org-invitations", orgID],
    queryFn: () => listOrgInvitations(orgID),
    enabled: canManage,
  });
  const invs = invitationsQuery.data ?? [];
  const offeredRoles = assignableRoles(viewer, ORG_SCOPE);
  const rolesNote = assignableRolesNote(viewer, ORG_SCOPE);
  // An invitation minted here names two roles: the TEAM role it grants in
  // the team it joins, and the ORG role it writes — decided apart, so a team
  // admin is not an org admin unless this form says so. Each picker is capped
  // by the server's own rule (requireRankToInvite): the team role by the
  // grant cap, which an org standing of admin — what this page's gate admits
  // — exempts; the org role by the minter's own org standing. Both are
  // applied all the same: the pickers then agree with the server from the
  // standing itself, not from an argument about the gate.
  const inviteRoles = invitableRoles(viewer, ORG_SCOPE, TEAM_ROLES);
  const inviteOrgRoles = invitableOrgRoles(viewer, ORG_SCOPE);
  // Mutation failures share the banner with either fetch error (mutation
  // wins, like the old single slot). They're tagged with their scope so a
  // stale one never outlives an org switch — the manual reload cleared it
  // there.
  const errScope = orgID;
  const [mutErrTag, setMutErrTag] = useState<{ scope: string; msg: string } | null>(null);
  const setMutErr = (msg: string | null) =>
    setMutErrTag(msg === null ? null : { scope: errScope, msg });
  const mutErr = mutErrTag && mutErrTag.scope === errScope ? mutErrTag.msg : null;
  const err =
    mutErr ??
    (membersQuery.error
      ? errorMessage(membersQuery.error)
      : invitationsQuery.error
        ? errorMessage(invitationsQuery.error)
        : null);
  const [busy, setBusy] = useState(false);
  const [draft, setDraft] = useState({ email: "", role: "member", org_role: "member", team_id: "" });
  // What the form will actually send, which is what the select must show.
  // `null` is a list with nothing in it: unreachable here, since the standing
  // the gate admits carries the whole ladder — kept because the list is data
  // and the alternative is an assertion on the value the form submits.
  const inviteRole = reconcileRole(inviteRoles, draft.role);
  // config_editor is off the ladder and writes no org membership (ADR-078):
  // the org-role picker has nothing to name then, and the form sends none.
  const inviteOrgRole =
    (inviteRole === "config_editor" || inviteRole === "config_curator") ? null : reconcileRole(inviteOrgRoles, draft.org_role);
  // The ids of this section's controls and of the texts they name — the
  // invitation form's three, and one per roster row below. All unique to this
  // instance: a module constant collides the day a second Members section
  // shares a page, and `getElementById` resolves the FIRST, so a label would
  // name the other form's control and a control would describe the other
  // section's reason.
  const sectionID = useId();
  const inviteEmailID = `${sectionID}-org-invite-email`;
  const inviteRoleID = `${sectionID}-org-invite-role`;
  const inviteTeamID = `${sectionID}-org-invite-team`;
  const inviteOrgRoleID = `${sectionID}-org-invite-org-role`;
  // Every invite issued in this session, newest first — tokens appear
  // once server-side, so a second invite must not clobber the first's
  // still-uncopied link.
  const [issued, setIssued] = useState<Array<{ email: string; token: string }>>([]);
  // Super-admin candidate lookup: the server matches an email PREFIX (or an
  // exact id), so this is a query rather than a list to filter. Debounced,
  // and never fired for a non-super-admin — the panel is not rendered for
  // them and the endpoint would refuse anyway.
  const [candidateSearch, setCandidateSearch] = useState("");
  const debouncedCandidateSearch = useDebounce(candidateSearch.trim(), 250);
  const candidateQuery = useQuery({
    queryKey: ["admin-users", "org-candidates", debouncedCandidateSearch],
    queryFn: () => listAdminUsers({ q: debouncedCandidateSearch, limit: 20 }),
    enabled: !!user?.is_super_admin && debouncedCandidateSearch !== "",
  });
  // Depends on the query DATA, not on `members` — that is `… ?? []`, a
  // fresh array each render, which would re-run this on every render in
  // exactly the state where memoising was the point.
  const candidates = useMemo(() => {
    const already = new Set((membersQuery.data ?? []).map((m) => m.user_id));
    return (candidateQuery.data?.users ?? [])
      .filter((u) => !already.has(u.id))
      .map((u) => ({ user_id: u.id, email: u.email, name: u.name }));
  }, [candidateQuery.data, membersQuery.data]);
  const { confirm, dialog } = useConfirm();

  // Post-mutation refresh: clear the shared error slot and refetch both lists.
  const reload = () => {
    setMutErr(null);
    void queryClient.invalidateQueries({ queryKey: ["org-members", orgID] });
    void queryClient.invalidateQueries({ queryKey: ["org-invitations", orgID] });
  };

  const invite = async (ev: React.FormEvent) => {
    ev.preventDefault();
    // Sent at the role the select SHOWS, like the team form: the cap reads
    // the roster, and a held pick must not outlive what was on screen.
    if (inviteRole == null) return;
    // Same ladder, same handover, slower door — see TeamPage.invite.
    if (!(await confirmOwnerGrant(confirm, inviteRole))) return;
    if (inviteOrgRole != null && !(await confirmOwnerGrant(confirm, inviteOrgRole))) return;
    setBusy(true);
    setMutErr(null);
    try {
      const r = await createOrgInvitation(orgID, {
        email: draft.email,
        role: inviteRole,
        org_role: inviteOrgRole ?? undefined,
        team_id: draft.team_id || undefined,
      });
      if (r.token) {
        const token = r.token;
        setIssued((list) => [{ email: draft.email, token }, ...list]);
      }
      setDraft({ email: "", role: "member", org_role: "member", team_id: draft.team_id });
      reload();
    } catch (e) {
      setMutErr(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  const cancel = async (id: string) => {
    const ok = await confirm({
      title: "Cancel invitation?",
      message: "Cancel this invitation?",
      confirmLabel: "Cancel invitation",
      confirmVariant: "danger",
    });
    if (!ok) return;
    try {
      await deleteOrgInvitation(orgID, id);
      reload();
    } catch (e) {
      setMutErr(errorMessage(e));
    }
  };

  // The demotion / owner-handover prompt lives in RoleSelect, so every
  // surface that writes a membership role inherits it instead of
  // re-deriving it against its own ladder.
  const setRole = async (userID: string, role: OrgRole) => {
    try {
      await updateOrgMemberRole(orgID, userID, role);
      reload();
    } catch (e) {
      setMutErr(errorMessage(e));
    }
  };

  const kick = async (userID: string) => {
    const ok = await confirm({
      title: "Remove member?",
      message:
        "Remove this member from the organization? They lose access to every team in it, and the pending invitations they created in it are revoked, except config_editor ones, which carry no org role. Any pending invitation addressed to the member themselves, in a team of this organization, is revoked too, whoever created it — an invitation link already sent stops working.",
      confirmLabel: "Remove member",
      confirmVariant: "danger",
    });
    if (!ok) return;
    try {
      await removeOrgMember(orgID, userID);
      reload();
    } catch (e) {
      setMutErr(errorMessage(e));
    }
  };

  return (
    <div className="space-y-6">
      {dialog}
      {err && (
        <InlineBanner tone="danger" layout="inline">
          {err}
        </InlineBanner>
      )}

      {/* Placing an EXISTING account in an org is super-admin only, on
          purpose: an org admin resolving arbitrary addresses would be able
          to probe which emails have an account on the platform. They keep
          the invitation below, which tells them nothing. */}
      {user?.is_super_admin && (
        <AddExistingMemberPanel
          title="Add an account that already exists"
          description={
            <>
              Super-admin only. Search by email prefix, or paste a user id. An
              org admin adds people through the invitation below — it works
              whether or not the address already has an account.
            </>
          }
          candidates={candidates}
          loading={candidateQuery.isFetching}
          busy={busy}
          roles={offeredRoles}
          defaultRole="member"
          queryPlaceholder="Search by email prefix, or paste a user id…"
          confirm={confirm}
          emptyMessage={
            candidateSearch.trim() === ""
              ? "Type an email prefix to find an account."
              : "No account matches, or they are already a member."
          }
          addLabel="Add to org"
          onQueryChange={setCandidateSearch}
          onAdd={async (userID, role) => {
            setMutErr(null);
            setBusy(true);
            try {
              await putOrgMember(orgID, userID, role as OrgRole);
              reload();
            } catch (e) {
              setMutErr(errorMessage(e));
            } finally {
              setBusy(false);
            }
          }}
        />
      )}

      {canManage && (
        <section className="bg-surface-1 border border-border-subtle rounded-[var(--radius-lg)] shadow-[var(--shadow-sm)] p-4 space-y-3">
          <h3 className="font-medium">Invite a member</h3>
          <form onSubmit={invite} className="flex gap-2 items-end">
            <div className="flex-1">
              <label htmlFor={inviteEmailID} className="sr-only">
                Email
              </label>
              <Input
                size="md"
                type="email"
                id={inviteEmailID}
                placeholder="email@example.com"
                value={draft.email}
                onChange={(e) => setDraft({ ...draft, email: e.target.value })}
                required
              />
            </div>
            <div>
              <label htmlFor={inviteRoleID} className="sr-only">
                Team role
              </label>
              <Select
                size="md"
                id={inviteRoleID}
                value={inviteRole ?? ""}
                disabled={inviteRole == null}
                onChange={(e) => setDraft({ ...draft, role: e.target.value })}
                title="The role the invitation grants in the team it joins"
              >
                {inviteRoles.map((r) => (
                  <option key={r} value={r}>
                    team {r}
                  </option>
                ))}
              </Select>
            </div>
            <div>
              <label htmlFor={inviteOrgRoleID} className="sr-only">
                Org role
              </label>
              <Select
                size="md"
                id={inviteOrgRoleID}
                value={inviteOrgRole ?? ""}
                disabled={inviteOrgRole == null}
                onChange={(e) => setDraft({ ...draft, org_role: e.target.value })}
                title={
                  inviteOrgRole == null
                    ? "A config editor joins no organization: there is no org role to name"
                    : "The role the invitation gives in this organization. An org admin manages every team in it, its members and its sign-in"
                }
              >
                {inviteOrgRole == null ? (
                  <option value="">no org role</option>
                ) : (
                  inviteOrgRoles.map((r) => (
                    <option key={r} value={r}>
                      org {r}
                    </option>
                  ))
                )}
              </Select>
            </div>
            {orgTeams.length > 0 && (
              <div>
                <label htmlFor={inviteTeamID} className="sr-only">
                  Team to join
                </label>
                <Select
                  size="md"
                  id={inviteTeamID}
                  value={draft.team_id}
                  onChange={(e) => setDraft({ ...draft, team_id: e.target.value })}
                  title="The team the invitation joins — accepting it grants the role above in that team. Named none, it joins the org's primary team"
                >
                  <option value="">The org's primary team (default)</option>
                  {orgTeams.map((t) => (
                    <option key={t.id} value={t.id}>
                      + team: {t.name}
                    </option>
                  ))}
                </Select>
              </div>
            )}
            <Button
              variant="primary"
              type="submit"
              loading={busy}
              disabled={inviteRole == null}
            >
              Send invite
            </Button>
          </form>
          {issued.map((inv) => (
            <InviteLinkPanel
              key={inv.token}
              email={inv.email}
              token={inv.token}
              onDismiss={() =>
                setIssued((list) => list.filter((x) => x.token !== inv.token))
              }
            />
          ))}
        </section>
      )}

      <section>
        <h3 className="font-medium mb-2">Members</h3>
        <Table caption="Organization members">
          <THead>
            <Th>Email</Th>
            <Th>Name</Th>
            <Th>Org role</Th>
            <Th align="right" srLabel="Actions" />
          </THead>
          <TBody>
            {members.map((m) => {
              const write = canWriteMember(
                viewer,
                { orgRole: m.role, teamRole: null },
                ORG_SCOPE,
              );
              // The reason is TEXT in the row, named by both controls it
              // explains: a disabled control leaves the tab order, so a
              // `title` on it reaches a mouse and nobody else. Prefixed like
              // the form's ids, and for the same reason: two Members sections
              // in one document would otherwise carry this id twice.
              const reasonID = `${sectionID}-org-member-rank-${m.user_id}`;
              return (
                <Tr key={m.user_id}>
                  <Td>{m.email ?? m.user_id}</Td>
                  <Td>{m.name ?? "—"}</Td>
                  <Td>
                    {canManage ? (
                      <>
                        <RoleSelect
                          value={m.role}
                          roles={
                            write.allowed ? roleOptions(offeredRoles, m.role) : [m.role]
                          }
                          disabled={!write.allowed}
                          describedBy={write.allowed ? undefined : reasonID}
                          ariaLabel={`Org role for ${m.email ?? m.user_id}`}
                          confirmChangeFrom={m.role}
                          confirm={confirm}
                          onChange={(role) => setRole(m.user_id, role as OrgRole)}
                        />
                        {write.reason && (
                          <p id={reasonID} className="text-caption text-fg-subtle mt-1">
                            {write.reason}
                          </p>
                        )}
                      </>
                    ) : (
                      m.role
                    )}
                  </Td>
                  <Td align="right">
                    {canManage && (
                      <Button
                        variant="danger"
                        size="sm"
                        disabled={!write.allowed}
                        aria-describedby={write.allowed ? undefined : reasonID}
                        onClick={() => kick(m.user_id)}
                      >
                        Remove
                      </Button>
                    )}
                  </Td>
                </Tr>
              );
            })}
          </TBody>
        </Table>
        {canManage && rolesNote && (
          <p className="text-caption text-fg-subtle mt-2">{rolesNote}</p>
        )}
      </section>

      {canManage && (
        <section>
          <h3 className="font-medium mb-2">Pending invitations</h3>
          {invs.length === 0 ? (
            <div className="text-fg-muted text-sm">None.</div>
          ) : (
            <Table caption="Pending organization invitations">
              <THead>
                <Th>Email</Th>
                <Th>Team role</Th>
                <Th>Org role</Th>
                <Th>Expires</Th>
                <Th align="right" srLabel="Actions" />
              </THead>
              <TBody>
                {invs.map((i) => (
                  <Tr key={i.id}>
                    <Td>{i.email}</Td>
                    <Td>{i.role}</Td>
                    <Td>{invitationOrgRoleLabel(i.role, i.org_role)}</Td>
                    <Td className="text-fg-muted">
                      {formatDateTime(i.expires_at)}
                    </Td>
                    <Td align="right">
                      <Button variant="danger" size="sm" onClick={() => cancel(i.id)}>
                        Cancel
                      </Button>
                    </Td>
                  </Tr>
                ))}
              </TBody>
            </Table>
          )}
        </section>
      )}
    </div>
  );
}

// OrgBilling is a read-only plan/quota summary for org members. Editing
// the caps is super-admin only (the platform admin console at
// /admin/orgs). The data comes from the org usage view.
export function OrgBilling({ orgID }: { orgID: string }) {
  const usageQuery = useQuery({
    queryKey: ["org-usage", orgID],
    queryFn: () => getOrgUsage(orgID),
  });
  const usage = usageQuery.data ?? null;
  const err = usageQuery.error ? errorMessage(usageQuery.error) : null;

  if (err) {
    return (
      <InlineBanner tone="danger" layout="inline">
        {err}
      </InlineBanner>
    );
  }
  if (!usage) {
    return (
      <div className="text-sm text-fg-muted">
        <Spinner size="sm" label="Loading usage" />
      </div>
    );
  }

  const rows: Array<[string, string]> = [
    ["Monthly run quota", usage.monthly_run_quota ? String(usage.monthly_run_quota) : "unlimited"],
    ["Runs this month", String(usage.runs_this_month)],
    ["Monthly cost cap", usage.monthly_cost_cap_usd ? fmtUSD(usage.monthly_cost_cap_usd) : "unlimited"],
    ["Spend this month", fmtUSD(usage.cost_usd_this_month)],
    ["Memory quota", fmtBytes(usage.effective_memory_quota_bytes)],
    ["Memory used", fmtBytes(usage.memory_used_bytes)],
    ["Teams", String(usage.teams ?? 0)],
    ["Members", String(usage.members)],
  ];

  return (
    <div className="space-y-4">
      <p className="text-sm text-fg-muted">
        The monthly budget is shared across every team in this organization. Caps
        are managed by platform admins.
      </p>
      <UsageReadErrors usage={usage} />
      <div className="bg-surface-1 border border-border-subtle rounded-[var(--radius-lg)] shadow-[var(--shadow-sm)] divide-y divide-border-subtle overflow-hidden">
        {rows.map(([k, v]) => (
          <div key={k} className="flex items-center justify-between px-4 py-2 text-sm">
            <span className="text-fg-muted">{k}</span>
            <span className="font-medium">{v}</span>
          </div>
        ))}
      </div>
    </div>
  );
}

// OrgTeams lists the org's teams (from the identity tree — no extra
// fetch for the member's own orgs) and lets an org admin create one.
// This is the real target of the OrgSwitcher's "create one" deep-link
// (/orgs/:id?tab=teams).
function OrgTeams({ orgID, canManage }: { orgID: string; canManage: boolean }) {
  const { orgs, reloadIdentity, selectTeam } = useAuth();
  const queryClient = useQueryClient();
  // Server-sourced for the same reason as the invitation dropdown above: a
  // list read out of the caller's tree is empty for a super-admin who is
  // not a member, and an empty list reads as "this org has no team".
  const teamsQuery = useQuery({
    queryKey: ["org-team-summaries", orgID],
    queryFn: () => listOrgTeamSummaries(orgID),
    staleTime: 30_000,
  });
  const teams = teamsQuery.data ?? [];
  // The caller's own role still comes from the tree — it is caller-scoped
  // and the server's team row has no such field. Absent for someone who
  // holds no grant, which is the honest answer rather than a blank that
  // looks like a missing value.
  const myTeams = orgs.find((o) => o.org_id === orgID)?.teams ?? [];
  const [draft, setDraft] = useState({ name: "", slug: "" });
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  const create = async () => {
    if (!draft.name.trim()) return;
    setBusy(true);
    setErr(null);
    try {
      const t = await createOrgTeam({
        name: draft.name.trim(),
        slug: draft.slug.trim() || undefined,
        org_id: orgID,
      });
      setDraft({ name: "", slug: "" });
      // The list is server-sourced now, so the tree reload alone no longer
      // refreshes it — and a super-admin creating a team in an org they do
      // not belong to never appears in that tree at all.
      await queryClient.invalidateQueries({ queryKey: ["org-team-summaries", orgID] });
      // The new team lands in the identity tree; switch to it so the
      // operator continues in the context they just created.
      await reloadIdentity();
      if (t?.id) await selectTeam(t.id);
    } catch (e) {
      setErr(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="space-y-4">
      <p className="text-sm text-fg-muted">
        Teams partition the organization's resources (repos, runs, boards,
        secrets). Most orgs need just one — the studio only surfaces team
        switching when there are several.
      </p>
      {err && <InlineBanner tone="danger">{err}</InlineBanner>}
      <Table caption="Teams of this organization">
        <THead>
          <Tr>
            <Th>Name</Th>
            <Th>Slug</Th>
            <Th>Your role</Th>
          </Tr>
        </THead>
        <TBody>
          {teams.length === 0 && (
            <Tr>
              <Td colSpan={3} className="text-fg-muted">
                No teams yet.
              </Td>
            </Tr>
          )}
          {teams.map((t) => {
            const role = myTeams.find((m) => m.team_id === t.id)?.role ?? null;
            return (
              <Tr key={t.id}>
                <Td>
                  {/* The drill-down this list was missing: an org's teams are
                      a way IN to them, not just an inventory. */}
                  <Link href={`/teams/${t.id}`} className="text-accent-text hover:underline">
                    {t.name}
                  </Link>
                  {t.personal && (
                    <span className="ml-2 text-xs text-fg-muted">personal</span>
                  )}
                  {t.status && t.status !== "active" && (
                    <span className="ml-2 text-xs text-warning-fg">{t.status}</span>
                  )}
                </Td>
                <Td className="font-mono text-xs">{t.slug}</Td>
                <Td className={role ? "" : "text-fg-muted"}>{role ?? "no grant"}</Td>
              </Tr>
            );
          })}
        </TBody>
      </Table>
      {canManage && (
        <div className="flex flex-wrap items-end gap-2">
          <label className="flex flex-col gap-1 text-xs text-fg-muted">
            Team name
            <Input
              size="sm"
              value={draft.name}
              onChange={(e) => setDraft((d) => ({ ...d, name: e.target.value }))}
              placeholder="e.g. Platform"
            />
          </label>
          <label className="flex flex-col gap-1 text-xs text-fg-muted">
            Slug (optional)
            <Input
              size="sm"
              value={draft.slug}
              onChange={(e) => setDraft((d) => ({ ...d, slug: e.target.value }))}
              placeholder="platform"
            />
          </label>
          <Button size="sm" onClick={() => void create()} disabled={busy || !draft.name.trim()}>
            {busy ? <Spinner size="sm" /> : "Create team"}
          </Button>
        </div>
      )}
    </div>
  );
}

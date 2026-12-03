// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Route, Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";

import type { AdminUserDetail } from "@/api/admin";
import { apiErrorFrom } from "@/api/client";
import { setupMatchMedia, expectNoViolationsStrict } from "@/__tests__/a11y/axeHelpers";

const getAdminUser = vi.fn<(id: string) => Promise<AdminUserDetail>>();
const eraseAdminUser = vi.fn<(id: string) => Promise<unknown>>();
const updateAdminUser = vi.fn<(id: string, input: unknown) => Promise<unknown>>();
const listOrgs = vi.fn(async () => [] as unknown[]);
const listAdminOrgTeams = vi.fn(async () => [] as unknown[]);

vi.mock("@/api/admin", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/api/admin")>();
  return {
    ...actual,
    getAdminUser: (id: string) => getAdminUser(id),
    eraseAdminUser: (id: string) => eraseAdminUser(id),
    updateAdminUser: (id: string, input: unknown) => updateAdminUser(id, input),
  };
});
vi.mock("@/api/orgs", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/api/orgs")>();
  return {
    ...actual,
    listOrgs: () => listOrgs(),
    listAdminOrgTeams: () => listAdminOrgTeams(),
  };
});
import UserDrawer from "./UserDrawer";

function detail(over: Partial<AdminUserDetail> = {}): AdminUserDetail {
  return {
    user: {
      id: "u1",
      email: "someone@externes.example.org",
      status: "active",
      is_super_admin: false,
      created_at: "2026-09-17T09:00:00Z",
    },
    has_password: true,
    orgs: [],
    teams: [],
    sso_links: [],
    ...over,
  };
}

// The real wouter, in the drawer's real place: the /admin console is mounted
// inside <Router base="/studio"> as a nested route, so a plain "/orgs/<id>"
// href would resolve against /studio/admin, not /studio. A stubbed <Link>
// renders the href it is handed and would never show that.
function renderDrawer() {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: 0 } },
  });
  const loc = memoryLocation({ path: "/studio/admin/users" });
  return render(
    <QueryClientProvider client={qc}>
      <Router hook={loc.hook} base="/studio">
        <Route path="/admin" nest>
          <UserDrawer userID="u1" onClose={() => {}} />
        </Route>
      </Router>
    </QueryClientProvider>,
  );
}

// Radix renders the dialog in a portal, outside render()'s container, so the
// drawer's own subtree is reached by role and not by the render result.
function mountDrawer(): HTMLElement {
  renderDrawer();
  return screen.getByRole("dialog");
}

setupMatchMedia();

beforeEach(() => {
  getAdminUser.mockReset();
  eraseAdminUser.mockReset().mockResolvedValue({});
  updateAdminUser.mockReset().mockResolvedValue({});
  listOrgs.mockReset().mockResolvedValue([]);
  listAdminOrgTeams.mockReset().mockResolvedValue([]);
});
afterEach(cleanup);

describe("UserDrawer", () => {
  // The account this whole console was built for: a GitHub login admitted
  // outside the SSO org allow-list. Active, an SSO link, no password, an
  // empty roster. Each fact alone reads as a broken deployment; the drawer
  // has to put them together, because that is the diagnosis an operator
  // spent a session arriving at by hand.
  it("names the submitter account instead of showing four unrelated facts", async () => {
    getAdminUser.mockResolvedValue(
      detail({
        has_password: false,
        sso_links: [
          { provider: "github", subject: "1234567", email: "someone@externes.example.org" },
        ],
      }),
    );
    renderDrawer();

    expect(await screen.findByText(/belongs to nothing/i)).toBeTruthy();
    // The two halves of "no way in" are both stated, not implied.
    expect(screen.getByText(/cannot sign in with a password/i)).toBeTruthy();
    expect(screen.getByText("github")).toBeTruthy();
    expect(screen.getByText("1234567")).toBeTruthy();
    expect(screen.getByText(/never/i)).toBeTruthy();
  });

  // The banner is a diagnosis, not decoration: an account that IS placed
  // must not carry it, or it names nothing.
  it("does not warn about a placed account", async () => {
    getAdminUser.mockResolvedValue(
      detail({
        orgs: [{ org_id: "o1", org_name: "SDPC", org_slug: "sdpc", role: "member" }],
        teams: [
          {
            team_id: "t1",
            team_name: "PIC",
            team_slug: "pic",
            org_id: "o1",
            org_name: "SDPC",
            role: "admin",
          },
        ],
      }),
    );
    renderDrawer();

    // Both rows link to the tenant they name, which is the drawer's other
    // job: an account's memberships are a way IN to those pages. The target
    // is the studio's own /orgs|/teams page — the console's /admin base must
    // not leak into it.
    expect(
      (await screen.findByRole("link", { name: "SDPC" })).getAttribute("href"),
    ).toBe("/studio/orgs/o1");
    expect(screen.getByRole("link", { name: "PIC" }).getAttribute("href")).toBe(
      "/studio/teams/t1",
    );
    expect(screen.queryByText(/belongs to nothing/i)).toBeNull();
  });

  // A team grant with no org membership behind it is drift the invariant
  // says cannot happen. Rendering it as an ordinary row would hide the one
  // case worth opening this page for.
  it("flags a team grant with no org membership behind it", async () => {
    getAdminUser.mockResolvedValue(
      detail({
        orgs: [],
        teams: [
          {
            team_id: "t9",
            team_name: "Orphan",
            team_slug: "orphan",
            org_id: "o9",
            org_name: "Gone",
            role: "admin",
            orphan_grant: true,
          },
        ],
      }),
    );
    renderDrawer();

    expect(await screen.findByText(/this grant should not exist/i)).toBeTruthy();
  });

  // The same missing boundary under a role that is mirrored up to no org
  // membership at all (config_editor, ADR-078): the row still shows — an
  // operator looking for the access an account holds needs it — but it is
  // not the drift to repair.
  it("reads an off-ladder grant's missing org membership as expected", async () => {
    getAdminUser.mockResolvedValue(
      detail({
        orgs: [],
        teams: [
          {
            team_id: "t9",
            team_name: "Configs",
            team_slug: "configs",
            org_id: "o9",
            org_name: "Nine",
            role: "config_editor",
            orphan_grant: true,
            off_ladder: true,
          },
        ],
      }),
    );
    renderDrawer();

    expect(
      await screen.findByText(/expected for this team-only role/i),
    ).toBeTruthy();
    expect(screen.queryByText(/this grant should not exist/i)).toBeNull();
  });

  // The server refuses a team grant for a user outside the team's org
  // (422). Rather than surface that refusal, the picker cannot express it:
  // with no org membership there is no team to pick, and the drawer says
  // which step comes first.
  it("offers no team picker until the account has an org", async () => {
    getAdminUser.mockResolvedValue(detail());
    renderDrawer();

    expect(
      await screen.findByText(/Add this account to an organization first/i),
    ).toBeTruthy();
    expect(screen.queryByLabelText("Team")).toBeNull();
    // And it never asked for teams it could not offer.
    await waitFor(() => expect(listAdminOrgTeams).not.toHaveBeenCalled());
  });

  it("offers the team picker once the account belongs to an org", async () => {
    getAdminUser.mockResolvedValue(
      detail({ orgs: [{ org_id: "o1", org_name: "SDPC", org_slug: "sdpc", role: "member" }] }),
    );
    renderDrawer();

    expect(await screen.findByLabelText("Team")).toBeTruthy();
    expect(screen.queryByText(/Add this account to an organization first/i)).toBeNull();
  });
});

// Every DISPLAY name deliberately collides, which is the shape a fixture with
// distinct names cannot judge: the two organizations share the name
// "Platform", and so do the two teams. What cannot repeat is each row's slug
// (`teams.slug` and `orgs.slug` are globally unique at the store), so that is
// what the names carry.
const PLACED = detail({
  orgs: [
    { org_id: "o1", org_name: "Platform", org_slug: "sdpc", role: "member" },
    { org_id: "o2", org_name: "Platform", org_slug: "dnum", role: "owner" },
  ],
  teams: [
    { team_id: "t1", team_name: "Core", team_slug: "pic", org_id: "o1", org_name: "Platform", role: "admin" },
    { team_id: "t2", team_name: "Core", team_slug: "acci", org_id: "o2", org_name: "Platform", role: "member" },
  ],
  sso_links: [{ provider: "github", subject: "1234567", email: "someone@externes.example.org" }],
});

// The ordinary shape: the names read straight off the rows.
const DISTINCT = detail({
  orgs: [
    { org_id: "o1", org_name: "SDPC", org_slug: "sdpc", role: "member" },
    { org_id: "o2", org_name: "DNUM", org_slug: "dnum", role: "owner" },
  ],
  teams: [
    { team_id: "t1", team_name: "PIC", team_slug: "pic", org_id: "o1", org_name: "SDPC", role: "admin" },
    { team_id: "t2", team_name: "Acci", team_slug: "acci", org_id: "o2", org_name: "DNUM", role: "member" },
  ],
});

describe("UserDrawer — repeated row controls name the row they act on", () => {
  // Every membership row carries the same verb and, in this fixture, the same
  // display name. Without the row's own identity in the name, a screen-reader
  // user hears "Remove, Remove" and has to count table rows to know which
  // organization the second one revokes.
  it("qualifies every control of a membership row by its tenant", async () => {
    getAdminUser.mockResolvedValue(PLACED);
    mountDrawer();

    expect(await screen.findByRole("button", { name: "Remove from sdpc" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Remove from dnum" })).toBeTruthy();
    // Both team rows display the name "Core" and the organization
    // "Platform": the slug is the only thing that separates them, and it is
    // rendered right under the name.
    expect(screen.getByRole("button", { name: "Revoke pic in Platform" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Revoke acci in Platform" })).toBeTruthy();
    // The role pickers sit in the same rows and repeat the same way: a fix
    // that stopped at the destructive button would leave the class open.
    expect(screen.getByRole("combobox", { name: "Org role for sdpc" })).toBeTruthy();
    expect(screen.getByRole("combobox", { name: "Org role for dnum" })).toBeTruthy();
    expect(
      screen.getByRole("combobox", { name: "Team role for pic in Platform" }),
    ).toBeTruthy();
    expect(
      screen.getByRole("combobox", { name: "Team role for acci in Platform" }),
    ).toBeTruthy();
    // The visible words are untouched: the name CONTAINS them (SC 2.5.3).
    for (const [visible, count] of [
      ["Remove", 2],
      ["Revoke", 2],
    ] as const) {
      expect(screen.getAllByText(visible)).toHaveLength(count);
    }
  });

  it("reads the organization each row displays, not an id", async () => {
    getAdminUser.mockResolvedValue(DISTINCT);
    mountDrawer();

    expect(await screen.findByRole("button", { name: "Revoke pic in SDPC" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Revoke acci in DNUM" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: /o1|o2/ })).toBeNull();
  });

  // The row this console exists for: a team grant whose org is gone carries
  // neither org name nor org id (both omitempty on the wire), and a template
  // that reads them straight announces "Revoke orphan in undefined".
  it("says so rather than announcing `undefined` for a grant with no org at all", async () => {
    getAdminUser.mockResolvedValue(
      detail({
        orgs: [],
        teams: [
          { team_id: "t9", team_name: "Orphan", team_slug: "orphan", role: "admin", orphan_grant: true },
        ],
      }),
    );
    mountDrawer();

    expect(await screen.findByRole("button", { name: "Revoke orphan in —" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: /undefined/ })).toBeNull();
    expect(screen.queryByRole("combobox", { name: /undefined/ })).toBeNull();
  });
});

describe("a11y / UserDrawer", () => {
  it("has no violation with both rosters loaded", async () => {
    getAdminUser.mockResolvedValue(PLACED);
    const dialog = mountDrawer();
    await screen.findByRole("table", { name: "Organizations this account belongs to" });
    await expectNoViolationsStrict(dialog, "UserDrawer");
  });

  it("has no violation on the unplaced account the console exists for", async () => {
    getAdminUser.mockResolvedValue(detail({ has_password: false }));
    const dialog = mountDrawer();
    await screen.findByText(/belongs to nothing/i);
    await expectNoViolationsStrict(dialog, "UserDrawer (unplaced)");
  });

  it("has no violation while the account is still loading", async () => {
    let release: (d: AdminUserDetail) => void = () => {};
    getAdminUser.mockReturnValue(
      new Promise<AdminUserDetail>((resolve) => {
        release = resolve;
      }),
    );
    const dialog = mountDrawer();
    // The slate is a named live region, not visible text (Spinner carries the
    // label on role=status), so it is asserted the way it is announced.
    await screen.findByRole("status", { name: "Loading account…" });
    await expectNoViolationsStrict(dialog, "UserDrawer (loading)");
    // Settled inside the test: released as the last statement, the query
    // resolves after cleanup has unmounted the drawer and react-query's
    // setState lands outside act(), attributed to whichever test runs next.
    release(detail());
    await waitFor(() =>
      expect(screen.queryByRole("status", { name: "Loading account…" })).toBeNull(),
    );
  });
});

describe("UserDrawer — erasure", () => {
  // The one irreversible act of the console: it asks before it acts, and
  // the request goes out only once the operator confirmed.
  it("asks before erasing, and erases the account it names once confirmed", async () => {
    getAdminUser.mockResolvedValue(detail());
    mountDrawer();

    fireEvent.click(
      await screen.findByRole("button", { name: "Effacer le compte (anonymisation)" }),
    );
    expect(await screen.findByText("Effacer ce compte ?")).toBeTruthy();
    expect(eraseAdminUser).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole("button", { name: "Effacer le compte" }));
    await waitFor(() => expect(eraseAdminUser).toHaveBeenCalledWith("u1"));
  });

  it("does not erase when the confirmation is declined", async () => {
    getAdminUser.mockResolvedValue(detail());
    mountDrawer();

    fireEvent.click(
      await screen.findByRole("button", { name: "Effacer le compte (anonymisation)" }),
    );
    fireEvent.click(await screen.findByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByText("Effacer ce compte ?")).toBeNull());
    expect(eraseAdminUser).not.toHaveBeenCalled();
  });

  // An erased account is a pseudonym: the drawer says so, offers no grant
  // (the server refuses every write, 409 user_erased) and never raises the
  // "belongs to nothing — it can sign in" warning, which is false of it.
  it("renders an erased account as a pseudonym with no roster and no erasure", async () => {
    getAdminUser.mockResolvedValue(
      detail({
        user: {
          id: "u1",
          email: "erased-u1@erased.invalid",
          status: "erased",
          is_super_admin: false,
          created_at: "2026-09-17T09:00:00Z",
          updated_at: "2026-11-03T10:00:00Z",
        },
        has_password: false,
      }),
    );
    mountDrawer();

    expect(await screen.findByText("Compte effacé (anonymisé)")).toBeTruthy();
    expect(screen.queryByText("Effacement incomplet")).toBeNull();
    expect(screen.queryByRole("button", { name: "Effacer le compte (anonymisation)" })).toBeNull();
    expect(screen.queryByText(/belongs to nothing/i)).toBeNull();
    expect(screen.queryByRole("button", { name: "Add to org" })).toBeNull();
    expect(screen.queryByText(/no way to sign in/i)).toBeNull();
  });

  // The erased status blocks sign-ins from the erasure's first step, so an
  // erasure interrupted before the anonymization leaves an erased account
  // still under its own address: the drawer says the erasure is incomplete
  // and offers to repeat it, which completes it.
  it("reads an erased account still under its own address as an incomplete erasure, and repeats it", async () => {
    getAdminUser.mockResolvedValue(
      detail({
        user: {
          id: "u1",
          email: "alice@example.org",
          status: "erased",
          is_super_admin: false,
          created_at: "2026-09-17T09:00:00Z",
          updated_at: "2026-11-03T10:00:00Z",
        },
        has_password: true,
      }),
    );
    mountDrawer();

    expect(await screen.findByText("Effacement incomplet")).toBeTruthy();
    expect(screen.queryByText("Compte effacé (anonymisé)")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Relancer l'effacement" }));
    await waitFor(() => expect(eraseAdminUser).toHaveBeenCalledWith("u1"));
  });

  // A complete erasure can still be repeated: the clean-up after the
  // anonymization does not show on the account row, and a repeat is a no-op
  // once everything is gone.
  it("keeps the repeat on a complete erasure", async () => {
    getAdminUser.mockResolvedValue(
      detail({
        user: {
          id: "u1",
          email: "erased-u1@erased.invalid",
          status: "erased",
          is_super_admin: false,
          created_at: "2026-09-17T09:00:00Z",
          updated_at: "2026-11-03T10:00:00Z",
        },
        has_password: false,
      }),
    );
    mountDrawer();

    fireEvent.click(await screen.findByRole("button", { name: "Relancer l'effacement" }));
    await waitFor(() => expect(eraseAdminUser).toHaveBeenCalledWith("u1"));
  });
});

describe("UserDrawer — the operator's email change", () => {
  async function openEmailEdit(): Promise<void> {
    renderDrawer();
    fireEvent.click(await screen.findByRole("button", { name: "Change email" }));
    fireEvent.change(screen.getByLabelText("New email"), {
      target: { value: "moved@example.org" },
    });
  }

  it("patches the account with the new email and re-reads its file", async () => {
    getAdminUser.mockResolvedValue(detail());
    await openEmailEdit();
    expect(screen.getByText("Takes effect at once; both addresses are notified.")).toBeTruthy();
    getAdminUser.mockResolvedValue(
      detail({ user: { ...detail().user, email: "moved@example.org" } }),
    );
    fireEvent.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() =>
      expect(updateAdminUser).toHaveBeenCalledWith("u1", { email: "moved@example.org" }),
    );
    // The edit closes and the file shows the address the server now holds.
    await waitFor(() => expect(screen.queryByLabelText("New email")).toBeNull());
    expect(await screen.findByText("moved@example.org", { selector: "span" })).toBeTruthy();
    expect(getAdminUser).toHaveBeenCalledTimes(2);
  });

  it("keeps the edit open and names a taken address in its own words", async () => {
    getAdminUser.mockResolvedValue(detail());
    updateAdminUser.mockRejectedValue(
      apiErrorFrom(409, {
        message: "identity: email already taken",
        errorCode: "email_taken",
        body: { error: "identity: email already taken", error_code: "email_taken" },
      }),
    );
    await openEmailEdit();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));

    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toBe("This address belongs to another account.");
    expect(screen.queryByText(/identity: email already taken/)).toBeNull();
    expect(screen.getByLabelText("New email")).toBeTruthy();
  });
});

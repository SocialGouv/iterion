// @vitest-environment jsdom
// The add-to-repo flow ends on "Launch now". It launches the bot just added
// the way the session launches a bot (#3416): in cloud by name — a team's own
// bot has no workspace path.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";

import type { BotEntryWithSchema } from "@/api/bots";
import type { ForgeTeamRepo } from "@/api/forgeConnections";

const session = vi.hoisted(() => ({ role: "admin" }));
vi.mock("@/auth/AuthContext", async () => {
  const actual = await vi.importActual<typeof import("@/auth/AuthContext")>("@/auth/AuthContext");
  const auth = () => ({
    activeTeam: { team_id: "t1", team_name: "Team" },
    activeTeamID: "t1",
    activeRole: session.role,
    user: { id: "u1", is_super_admin: false },
    orgs: [{ org_id: "o1", org_role: "member", teams: [{ team_id: "t1", role: session.role }] }],
  });
  return { ...actual, useAuth: auth, useMaybeAuth: auth };
});

vi.mock("@/api/forgeConnections", async () => {
  const actual =
    await vi.importActual<typeof import("@/api/forgeConnections")>("@/api/forgeConnections");
  return {
    ...actual,
    listTeamForgeRepos: vi.fn(async () => [
      {
        connection_id: "c1",
        provider: "gitlab",
        repo_full_name: "org/api",
        integration_id: "i1",
        bot_ids: ["nestor"],
        sync_issues_enabled: false,
      } as ForgeTeamRepo,
    ]),
    listForgeConnections: vi.fn(async () => []),
  };
});
vi.mock("@/api/secrets", async () => {
  const actual = await vi.importActual<typeof import("@/api/secrets")>("@/api/secrets");
  return { ...actual, listTeamSecrets: vi.fn(async () => []) };
});

import { useBotsStore } from "@/store/bots";
import { useServerInfoStore } from "@/store/serverInfo";

import AddToRepoDrawer from "./AddToRepoDrawer";

// A team's own bot: stored, so the registry gives it no workspace path.
const teamBot = {
  name: "nestor",
  display_name: "Nestor",
  path: "",
  origin: "tenant",
  is_bundle: true,
  invocations: [{ kind: "forge", forge: { event: "merge_request" } }],
} as unknown as BotEntryWithSchema;

function renderDone() {
  const loc = memoryLocation({
    path: "/bots/nestor?add=1&addStep=done&repos=c1%3A%3Aorg%2Fapi",
    record: true,
  });
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <Router hook={loc.hook} searchHook={loc.searchHook}>
        <AddToRepoDrawer mode="bot-first" teamID="t1" bot={teamBot} />
      </Router>
    </QueryClientProvider>,
  );
  return loc;
}

beforeEach(() => {
  vi.clearAllMocks();
  session.role = "admin";
  useServerInfoStore.setState({ info: { mode: "cloud" } as never });
  useBotsStore.setState({ bots: [teamBot], loading: false, error: null });
});
// A control held for a reason stays focusable: it says it is unavailable
// (aria-disabled) and its description is the reason (HeldControl).
const held = (el: HTMLElement | null) =>
  !!el && ((el as HTMLButtonElement).disabled || el.getAttribute("aria-disabled") === "true");
const heldReason = (el: HTMLElement | null) =>
  el?.getAttribute("aria-disabled") === "true"
    ? (document.getElementById(el.getAttribute("aria-describedby") ?? "")?.textContent ?? "")
    : "";

const last = (h: string[] | undefined) => h?.[h.length - 1];

afterEach(cleanup);

describe("AddToRepoDrawer — the done step", () => {
  it("opens the added team bot's named launch form", async () => {
    const loc = renderDone();
    const launch = (await screen.findByRole("button", { name: "Launch now Nestor" })) as HTMLButtonElement;
    expect(held(launch)).toBe(false);
    fireEvent.click(launch);
    expect(last(loc.history)).toBe("/runs/new?bot=nestor");
  });

  it("holds Launch now for a member, who may not read the bot's program", async () => {
    session.role = "member";
    renderDone();
    const launch = (await screen.findByRole("button", { name: "Launch now Nestor" })) as HTMLButtonElement;
    expect(launch.disabled).toBe(false);
    expect(heldReason(launch)).toContain("`iterion remote runs launch --bot nestor`");
  });

  it("goes back to the bot's setup by closing the flow, keeping the page", async () => {
    const loc = renderDone();
    fireEvent.click(await screen.findByRole("button", { name: "Back to setup" }));
    expect(last(loc.history)).toBe("/bots/nestor");
  });

  it("starts another round on the repo picker", async () => {
    const loc = renderDone();
    fireEvent.click(await screen.findByRole("button", { name: "Add to another repo" }));
    expect(last(loc.history)).toBe("/bots/nestor?add=1&addStep=target");
  });
});

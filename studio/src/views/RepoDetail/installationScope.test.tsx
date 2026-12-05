// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";

import type { ForgeIntegration, ForgeTeamRepo } from "@/api/forgeConnections";

import { encodeRepoKey } from "@/views/RepoDetail/repoKey";

let repoRow: ForgeTeamRepo;
let integrations: ForgeIntegration[] = [];

vi.mock("wouter", async () => {
  const actual = await vi.importActual<typeof import("wouter")>("wouter");
  return { ...actual, useSearch: () => "installation=i1&bot=feature-dev", useParams: () => ({ key: encodeRepoKey("c1::org/api") }) };
});

vi.mock("@/hooks/useActiveRepo", () => ({
  useActiveRepo: () => ({
    activeRepo: repoRow,
    overview: false,
    repos: [repoRow],
    loading: false,
    enabled: true,
    choose: vi.fn(),
    teamID: "t1",
  }),
}));

vi.mock("@/hooks/useCanManageTeam", () => ({ useCanManageTeam: () => true }));

vi.mock("@/api/forgeConnections", async () => {
  const actual =
    await vi.importActual<typeof import("@/api/forgeConnections")>("@/api/forgeConnections");
  return {
    ...actual,
    listForgeIntegrations: vi.fn(async () => integrations),
    updateForgeRepoBots: vi.fn(async () => ({})),
  };
});

vi.mock("@/api/schedules", async () => {
  const actual = await vi.importActual<typeof import("@/api/schedules")>("@/api/schedules");
  return { ...actual, listTeamSchedules: vi.fn(async () => []) };
});

import { useBotsStore } from "@/store/bots";

import RepoDetailView from "@/views/RepoDetail/index";


const row = (): ForgeTeamRepo =>
  ({
    connection_id: "c1",
    connection_status: "active",
    provider: "gitlab",
    repo_full_name: "org/api",
    integration_id: "i1",
    bot_ids: ["review-pr"],
    sync_issues_enabled: false,
    gates_merges: true,
  }) as ForgeTeamRepo;

const integration = (launchVars?: Record<string, string>): ForgeIntegration =>
  ({
    id: "i1",
    connection_id: "c1",
    provider: "gitlab",
    repo_full_name: "org/api",
    bot_ids: ["review-pr"],
    events_normalized: ["merge_request"],
    webhook_id: "w1",
    hook_id: "h1",
    launch_vars: launchVars,
    created_at: "2026-10-01T00:00:00Z",
  }) as ForgeIntegration;

const renderPage = () =>
  render(
    <QueryClientProvider
      client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
    >
      <RepoDetailView />
    </QueryClientProvider>,
  );

beforeEach(() => {
  vi.clearAllMocks();
  repoRow = row();
  integrations = [integration({ review_tier: "audit", gate_context: "iterion/revi" })];
  useBotsStore.setState({ bots: [], loading: false, error: null });
});

afterEach(cleanup);


it("uses the fresh installation for a newly attached bot",async()=>{
 integrations=[{...integration(),bot_ids:["review-pr","feature-dev"]}];
 renderPage();
 await screen.findByLabelText("Bot sur ce dépôt");
 expect(screen.queryByText("Ce bot n’est pas branché sur cette installation.")).toBeNull();
 expect(screen.getByRole("option",{name:"feature-dev"})).toBeTruthy();
 expect(screen.getByLabelText("Surcharges du déclenchement d’issues")).toBeTruthy();
});
it("refuses an editor for a bot removed from the fresh installation",async()=>{
 repoRow={...row(),bot_ids:["review-pr","feature-dev"]};
 integrations=[integration()];
 renderPage();
 await screen.findByLabelText("Bot sur ce dépôt");
 expect(screen.getByText("Ce bot n’est pas branché sur cette installation.")).toBeTruthy();
 expect(screen.queryByLabelText("Surcharges du déclenchement d’issues")).toBeNull();
});

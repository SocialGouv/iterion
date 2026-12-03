// @vitest-environment jsdom
// The super-admin teams table shows the cap that applies: the platform's
// override of an executor cap (#3753) when one is set, beside the team's
// own value, never the team's own value alone.
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";

const state = vi.hoisted(() => ({ teams: [] as Array<Record<string, unknown>> }));

vi.mock("@/api/orgs", async () => {
  const actual = await vi.importActual<typeof import("@/api/orgs")>("@/api/orgs");
  return { ...actual, listAdminOrgTeams: vi.fn(async () => state.teams) };
});

import { OrgTeamsSection } from "./OrgTeamsSection";

afterEach(cleanup);

function renderSection() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={qc}>
      <OrgTeamsSection orgID="o1" />
    </QueryClientProvider>,
  );
}

describe("OrgTeamsSection executor caps", () => {
  it("shows the platform override, and the team's own value beside it", async () => {
    state.teams = [
      { id: "t1", name: "alpha", slug: "alpha", status: "active", max_concurrent_runs: 3, max_concurrent_runs_override: 50, launch_rate_per_min: 5, launch_rate_per_min_override: -1 },
    ];
    renderSection();
    expect(await screen.findByText("50 (override; own 3)")).toBeTruthy();
    expect(screen.getByText("unbounded (override; own 5)")).toBeTruthy();
  });

  it("shows the team's own value when no override is set", async () => {
    state.teams = [{ id: "t2", name: "beta", slug: "beta", status: "active", max_concurrent_runs: 4 }];
    renderSection();
    expect(await screen.findByText("4")).toBeTruthy();
    expect(screen.queryByText(/override/)).toBeNull();
  });
});

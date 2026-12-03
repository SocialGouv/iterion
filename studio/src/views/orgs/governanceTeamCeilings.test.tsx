// @vitest-environment jsdom
// The per-team caps row carries the team's monthly ceilings (ADR-175 D2):
// it shows them, sends only the fields the operator changed, accepts the
// explicit -1, and a viewer reads an unset ceiling as the org's limit. Each
// monthly ceiling shows what the team used of it this month (#4022), and an
// unknown month reads as unavailable, never as zero.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";

const state = vi.hoisted(() => ({
  teams: [] as Array<Record<string, unknown>>,
  usage: vi.fn(async (_org: string): Promise<Record<string, unknown>> => ({ team_usage: [] })),
  update: vi.fn(async (_org: string, _team: string, _caps: Record<string, unknown>) => undefined),
}));

vi.mock("@/api/orgGovernance", async () => {
  const actual =
    await vi.importActual<typeof import("@/api/orgGovernance")>("@/api/orgGovernance");
  return {
    ...actual,
    getOrgSettings: vi.fn(async () => ({ require_provision_approval: false })),
    getOrgRoutingPolicy: vi.fn(async () => null),
    listOrgTeamSummaries: vi.fn(async () => state.teams),
    listOrgProvisionApprovals: vi.fn(async () => []),
    updateOrgTeamCaps: state.update,
  };
});

vi.mock("@/api/usage", async () => {
  const actual = await vi.importActual<typeof import("@/api/usage")>("@/api/usage");
  return { ...actual, getOrgUsage: state.usage };
});

import GovernanceTab from "./GovernanceTab";

afterEach(cleanup);

beforeEach(() => {
  state.update.mockClear();
  state.usage.mockReset();
  state.usage.mockImplementation(async () => ({ team_usage: [] }));
  state.teams = [
    {
      id: "t1",
      name: "alpha",
      slug: "alpha",
      status: "active",
      max_concurrent_runs: 3,
      monthly_run_quota: 40,
      monthly_cost_cap_usd: 12.5,
    },
  ];
});

function renderTab(canManage: boolean) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={qc}>
      <GovernanceTab orgID="o1" canManage={canManage} />
    </QueryClientProvider>,
  );
}

describe("GovernanceTab per-team monthly ceilings", () => {
  it("shows the stored ceilings and sends only the changed one", async () => {
    renderTab(true);
    const runs = (await screen.findByLabelText("Monthly run ceiling for alpha")) as HTMLInputElement;
    const usd = screen.getByLabelText("Monthly LLM cost ceiling for alpha") as HTMLInputElement;
    expect(runs.value).toBe("40");
    expect(usd.value).toBe("12.5");
    fireEvent.change(usd, { target: { value: "20" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(state.update).toHaveBeenCalledTimes(1));
    expect(state.update).toHaveBeenCalledWith("o1", "t1", { monthly_cost_cap_usd: 20 });
  });

  it("accepts the explicit -1 for a ceiling", async () => {
    renderTab(true);
    const runs = await screen.findByLabelText("Monthly run ceiling for alpha");
    fireEvent.change(runs, { target: { value: "-1" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(state.update).toHaveBeenCalledTimes(1));
    expect(state.update).toHaveBeenCalledWith("o1", "t1", { monthly_run_quota: -1 });
  });

  it("refuses an explicit unbounded executor cap, sending nothing", async () => {
    renderTab(true);
    const conc = await screen.findByLabelText("Max concurrent runs for alpha");
    fireEvent.change(conc, { target: { value: "-1" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText(/executor caps must be non-negative/i)).toBeTruthy();
    expect(state.update).not.toHaveBeenCalled();
  });

  it("refuses a negative dollar ceiling other than -1, sending nothing", async () => {
    renderTab(true);
    const usd = await screen.findByLabelText("Monthly LLM cost ceiling for alpha");
    fireEvent.change(usd, { target: { value: "-3" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText(/monthly dollar ceiling must be/i)).toBeTruthy();
    expect(state.update).not.toHaveBeenCalled();
  });

  it("reads an unset ceiling as the org's limit for a viewer", async () => {
    state.teams = [
      { id: "t2", name: "beta", slug: "beta", status: "active", monthly_run_quota: -1, max_concurrent_runs: -1 },
    ];
    renderTab(false);
    expect(await screen.findByText("beta")).toBeTruthy();
    expect(screen.getAllByText("org limit")).toHaveLength(2);
    // An explicit unbounded executor cap reads as such, never as a raw -1.
    expect(screen.getByText("unbounded")).toBeTruthy();
    expect(screen.queryByText("-1")).toBeNull();
  });

  it("shows what the team used of each monthly ceiling", async () => {
    state.usage.mockImplementation(async () => ({
      team_usage: [{ team_id: "t1", name: "alpha", runs_this_month: 7, cost_usd_this_month: 3.25, monthly_run_quota: 40, monthly_cost_cap_usd: 12.5 }],
    }));
    renderTab(true);
    expect(await screen.findByText("used: 7")).toBeTruthy();
    expect(screen.getByText("used: $3.25")).toBeTruthy();
    expect(state.usage).toHaveBeenCalledWith("o1");
  });

  it("reads a team month the server could not read as unavailable, never zero", async () => {
    state.usage.mockImplementation(async () => ({
      team_usage: [{ team_id: "t1", name: "alpha", runs_this_month: 0, cost_usd_this_month: 0, monthly_run_quota: 40, monthly_cost_cap_usd: 12.5, usage_error: "the team's month could not be read: store down" }],
    }));
    renderTab(false);
    expect(await screen.findAllByText("used: unavailable")).toHaveLength(2);
    expect(screen.queryByText("used: 0")).toBeNull();
    expect(screen.queryByText("used: $0.00")).toBeNull();
  });

  it("shows no use for a team the server shows this caller no row of", async () => {
    state.teams = [
      { id: "t1", name: "alpha", slug: "alpha", status: "active", monthly_run_quota: 40 },
      { id: "t2", name: "beta", slug: "beta", status: "active", monthly_run_quota: 10 },
    ];
    state.usage.mockImplementation(async () => ({
      team_usage: [{ team_id: "t1", name: "alpha", runs_this_month: 7, cost_usd_this_month: 1, monthly_run_quota: 40, monthly_cost_cap_usd: 0 }],
    }));
    renderTab(false);
    expect(await screen.findByText("used: 7")).toBeTruthy();
    expect(screen.getAllByText(/^used:/)).toHaveLength(2);
    expect(screen.queryByText("used: unavailable")).toBeNull();
  });

  it("names the platform override of an executor cap", async () => {
    state.teams = [
      { id: "t1", name: "alpha", slug: "alpha", status: "active", max_concurrent_runs: 3, max_concurrent_runs_override: 50, launch_rate_per_min_override: -1 },
    ];
    renderTab(true);
    expect(await screen.findByText("platform override: 50")).toBeTruthy();
    expect(screen.getByText("platform override: unbounded")).toBeTruthy();
  });

  it("keeps the ceilings editable when the usage fetch fails", async () => {
    state.usage.mockImplementation(async () => {
      throw new Error("usage down");
    });
    renderTab(true);
    expect(await screen.findAllByText("used: unavailable")).toHaveLength(2);
    const runs = screen.getByLabelText("Monthly run ceiling for alpha") as HTMLInputElement;
    expect(runs.value).toBe("40");
  });
});

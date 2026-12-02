// @vitest-environment jsdom
// The per-team caps row carries the team's monthly ceilings (ADR-175 D2):
// it shows them, sends only the fields the operator changed, accepts the
// explicit -1, and a viewer reads an unset ceiling as the org's limit.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";

const state = vi.hoisted(() => ({
  teams: [] as Array<Record<string, unknown>>,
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

import GovernanceTab from "./GovernanceTab";

afterEach(cleanup);

beforeEach(() => {
  state.update.mockClear();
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
});

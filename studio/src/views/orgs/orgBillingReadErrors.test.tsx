// @vitest-environment jsdom
// The org members' usage summary names the reads that failed above its
// figures, so a partial month never reads as a complete one.
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";

const state = vi.hoisted(() => ({
  usage: vi.fn(async (_org: string): Promise<Record<string, unknown>> => ({})),
}));

vi.mock("@/api/usage", async () => {
  const actual = await vi.importActual<typeof import("@/api/usage")>("@/api/usage");
  return { ...actual, getOrgUsage: state.usage };
});

import { OrgBilling } from "./OrgPage";

afterEach(cleanup);

describe("OrgBilling", () => {
  it("names the usage reads that failed", async () => {
    state.usage.mockImplementation(async () => ({
      members: 1, teams: 1, effective_memory_quota_bytes: 0, monthly_run_quota: 0,
      runs_this_month: 0, cost_usd_this_month: 0, memory_used_bytes: 0,
      read_errors: ["the org's month could not be read: down"],
    }));
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={qc}>
        <OrgBilling orgID="o1" />
      </QueryClientProvider>,
    );
    expect(await screen.findByText("the org's month could not be read: down")).toBeTruthy();
  });
});

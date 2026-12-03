// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { RunPolicyLevel, RunPolicyView } from "@/api/runPolicy";

const getRunPolicy = vi.fn();
const putRunPolicy = vi.fn();
vi.mock("@/api/runPolicy", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/runPolicy")>()),
  getRunPolicy: (...args: unknown[]) => getRunPolicy(...args),
  putRunPolicy: (...args: unknown[]) => putRunPolicy(...args),
}));

import { isWarmWindow, runPolicyPath } from "@/api/runPolicy";
import RunPolicySection from "./RunPolicySection";

const TEAM: RunPolicyLevel = { scope: "team", teamID: "t-1" };

function view(over: Partial<RunPolicyView> = {}): RunPolicyView {
  return {
    scope: "team",
    scope_id: "t-1",
    policy: { human_pause_warm: "5m" },
    updated_at: "2026-12-03T10:00:00Z",
    effective: { human_pause_warm: "5m", sources: { human_pause_warm: "team" } },
    ...over,
  };
}

function renderSection(level: RunPolicyLevel, canManage = true) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <RunPolicySection level={level} canManage={canManage} />
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  getRunPolicy.mockReset();
  putRunPolicy.mockReset();
});
afterEach(cleanup);

describe("runPolicyPath", () => {
  it("names each level's route, a bot's name escaped", () => {
    expect(runPolicyPath({ scope: "platform" })).toBe("/admin/run-policy");
    expect(runPolicyPath({ scope: "org", orgID: "o-1" })).toBe("/orgs/o-1/run-policy");
    expect(runPolicyPath(TEAM)).toBe("/teams/t-1/run-policy");
    expect(runPolicyPath({ scope: "bot", teamID: "t-1", bot: "revi/review" })).toBe("/teams/t-1/bots/revi%2Freview/run-policy");
  });
});

describe("isWarmWindow", () => {
  it("accepts a Go duration, 0 included, and refuses anything else", () => {
    for (const ok of ["15m", "90s", "1h30m", "0s", "0", "1.5h"]) expect(isWarmWindow(ok)).toBe(true);
    for (const bad of ["", "-1m", "soon", "15", "15 m", "m"]) expect(isWarmWindow(bad)).toBe(false);
  });
});

describe("RunPolicySection", () => {
  it("shows what the level resolves to and where it comes from", async () => {
    getRunPolicy.mockResolvedValue(view({ policy: null, effective: { human_pause_warm: "15m", sources: { human_pause_warm: "platform" } } }));
    renderSection(TEAM);
    expect((await screen.findByTestId("run-policy-effective")).textContent).toContain("15m, from the platform level");
  });

  it("saves the level's window under the updated_at it read", async () => {
    getRunPolicy.mockResolvedValue(view());
    putRunPolicy.mockResolvedValue(view({ policy: { human_pause_warm: "20m" } }));
    renderSection(TEAM);
    const input = await screen.findByLabelText("This level");
    fireEvent.change(input, { target: { value: "20m" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(putRunPolicy).toHaveBeenCalledTimes(1));
    expect(putRunPolicy).toHaveBeenCalledWith(TEAM, {
      policy: { human_pause_warm: "20m" },
      expected_updated_at: "2026-12-03T10:00:00Z",
    });
  });

  it("refuses a window that is no duration before any write", async () => {
    getRunPolicy.mockResolvedValue(view());
    renderSection(TEAM);
    fireEvent.change(await screen.findByLabelText("This level"), { target: { value: "soon" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText(/is not a duration/)).toBeTruthy();
    expect(putRunPolicy).not.toHaveBeenCalled();
  });

  it("clears the level so it inherits again", async () => {
    getRunPolicy.mockResolvedValue(view());
    putRunPolicy.mockResolvedValue(view({ policy: null }));
    renderSection(TEAM);
    fireEvent.click(await screen.findByRole("button", { name: "Inherit" }));
    await waitFor(() => expect(putRunPolicy).toHaveBeenCalledWith(TEAM, { policy: null, expected_updated_at: "2026-12-03T10:00:00Z" }));
  });

  it("offers no write to a reader who cannot manage the level", async () => {
    getRunPolicy.mockResolvedValue(view());
    renderSection(TEAM, false);
    expect(((await screen.findByLabelText("This level")) as HTMLInputElement).disabled).toBe(true);
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Inherit" })).toBeNull();
  });
});

// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";

import type { ServerInfo } from "@/api/types";
import { useServerInfoStore } from "@/store/serverInfo";

const getMaintenanceNotice = vi.fn();
vi.mock("@/api/maintenance", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/api/maintenance")>();
  return { ...actual, getMaintenanceNotice: () => getMaintenanceNotice() };
});

import { maintenanceNoticeQueryKey } from "@/api/maintenance";
import MaintenanceBanner from "./MaintenanceBanner";

function renderBanner() {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: 0 } },
  });
  render(
    <QueryClientProvider client={qc}>
      <MaintenanceBanner />
    </QueryClientProvider>,
  );
  return qc;
}

// Wait for the notice query to SETTLE before asserting an absence: an
// absent banner before the fetch resolves proves nothing.
async function settled(qc: QueryClient, status: "success" | "error") {
  await waitFor(() =>
    expect(qc.getQueryState(maintenanceNoticeQueryKey)?.status).toBe(status),
  );
}

function setAuthRequired(required: boolean) {
  useServerInfoStore.setState({
    info: { auth_required: required } as ServerInfo,
  });
}

beforeEach(() => {
  getMaintenanceNotice.mockReset();
  setAuthRequired(true);
});
afterEach(() => {
  cleanup();
  useServerInfoStore.setState({ info: null });
});

describe("MaintenanceBanner", () => {
  it("tells a signed-in user that launches are paused, with the reason", async () => {
    getMaintenanceNotice.mockResolvedValue({
      fence_launches: true,
      since: "2026-12-01T18:00:00Z",
      reason: "Migration v8, changement CHG-123",
    });
    renderBanner();
    const banner = await screen.findByTestId("maintenance-banner");
    expect(banner.getAttribute("role")).toBe("status");
    expect(banner.textContent).toContain(
      "Maintenance en cours : les nouveaux lancements sont suspendus.",
    );
    expect(banner.textContent).toContain("Motif : Migration v8, changement CHG-123");
    expect(banner.textContent).toContain("depuis le");
  });

  it("renders nothing while the fence is disarmed", async () => {
    getMaintenanceNotice.mockResolvedValue({ fence_launches: false });
    const qc = renderBanner();
    await settled(qc, "success");
    expect(getMaintenanceNotice).toHaveBeenCalledTimes(1);
    expect(screen.queryByTestId("maintenance-banner")).toBeNull();
  });

  it("renders nothing, without crashing, when the notice cannot be read", async () => {
    getMaintenanceNotice.mockRejectedValue(new Error("HTTP 503"));
    const qc = renderBanner();
    await settled(qc, "error");
    expect(screen.queryByTestId("maintenance-banner")).toBeNull();
  });

  it("does not poll where there is no sign-in (a local studio has no fence)", async () => {
    setAuthRequired(false);
    getMaintenanceNotice.mockResolvedValue({ fence_launches: true, reason: "x" });
    const qc = renderBanner();
    await waitFor(() =>
      expect(qc.getQueryState(maintenanceNoticeQueryKey)?.fetchStatus).toBe("idle"),
    );
    expect(getMaintenanceNotice).not.toHaveBeenCalled();
    expect(screen.queryByTestId("maintenance-banner")).toBeNull();
  });
});

import { afterEach, describe, expect, it, vi } from "vitest";

import { getMaintenanceNotice } from "./maintenance";

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("getMaintenanceNotice", () => {
  it("GETs /api/me/maintenance, the route every signed-in user reads", async () => {
    const fetchMock = vi.fn(() =>
      Promise.resolve(
        new Response(JSON.stringify({ fence_launches: false }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        }),
      ),
    );
    vi.stubGlobal("fetch", fetchMock);

    await expect(getMaintenanceNotice()).resolves.toEqual({ fence_launches: false });

    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, init] = fetchMock.mock.calls[0] as unknown as [string, RequestInit | undefined];
    expect(url).toBe("/api/me/maintenance");
    expect(init?.method ?? "GET").toBe("GET");
  });
});

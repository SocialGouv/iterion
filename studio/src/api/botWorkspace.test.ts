import { beforeEach, expect, it, vi } from "vitest";
import { request } from "./client";
import { getWorkspaceConfiguration } from "./botWorkspace";

vi.mock("./client", () => ({ request: vi.fn() }));
beforeEach(() => vi.clearAllMocks());
it.each(["team_id", "bot", "target", "source"])("rejects configuration from a different %s", async field => {
 vi.mocked(request).mockResolvedValue({team_id:"t1", bot:"review-pr", target:"one", source:"webhook", [field]:"other"});
 await expect(getWorkspaceConfiguration("t1", "review-pr", "one", "webhook")).rejects.toThrow("does not match");
});

// @vitest-environment jsdom
// A preselected bot the list does not offer (here: not repo-capable) could be
// neither seen nor unticked: it is never previewed or enabled.
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";

import type { BotEntryWithSchema } from "@/api/bots";
import type { ForgeConnection } from "@/api/forgeConnections";

vi.mock("@/api/forgeConnections", async () => {
  const actual =
    await vi.importActual<typeof import("@/api/forgeConnections")>("@/api/forgeConnections");
  return {
    ...actual,
    listForgeRepos: vi.fn(async () => [{ full_name: "org/api", can_admin: true }]),
    getForgeConnectionHealth: vi.fn(async () => null),
    listForgeIntegrations: vi.fn(async () => []),
    previewForgeEnable: vi.fn(async () => ({
      events_normalized: [],
      forge_native_events: [],
      scopes: {},
      secrets: [],
      commands: [],
      identity: { handle: "b", provider: "gitlab", base_url: "" },
      gates_merges: false,
      hook_base_url: "https://x.example",
      conflicts: [],
    })),
    enableForgeRepoBots: vi.fn(async () => ({
      integration_id: "i",
      webhook_id: "w",
      hook_id: "h",
      managed_secret_id: "s",
      bot_ids: [],
      created: true,
    })),
  };
});

import { enableForgeRepoBots, previewForgeEnable } from "@/api/forgeConnections";

import { RepoBotsSettings } from "./RepoBotsSettings";

const revi = {
  name: "review-pr",
  display_name: "Revi",
  invocations: [{ kind: "forge", forge: { event: "merge_request" } }],
} as unknown as BotEntryWithSchema;

beforeAll(() => {
  class RO {
    observe() {}
    unobserve() {}
    disconnect() {}
  }
  vi.stubGlobal("ResizeObserver", RO);
});
beforeEach(() => vi.clearAllMocks());
afterEach(cleanup);

describe("RepoBotsSettings — preselection", () => {
  it("never sends a preselected bot the list does not show", async () => {
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <Router hook={memoryLocation({ path: "/" }).hook}>
          <RepoBotsSettings
            teamID="t1"
            conn={{ id: "c1", provider: "gitlab", kind: "pat" } as ForgeConnection}
            repoBots={[revi]}
            preselectBot="notes-bot"
            onDone={() => {}}
            onCancel={() => {}}
            onError={() => {}}
          />
        </Router>
      </QueryClientProvider>,
    );
    await screen.findByRole("option", { name: "org/api" });
    fireEvent.change(screen.getByLabelText("Repository"), { target: { value: "org/api" } });
    fireEvent.click(screen.getByRole("checkbox"));
    const btn = () => screen.getByRole("button", { name: "Enable" }) as HTMLButtonElement;
    await waitFor(() => expect(btn().disabled).toBe(false));
    const calls = vi.mocked(previewForgeEnable).mock.calls;
    expect(calls[calls.length - 1]?.[3]).toEqual(["review-pr"]);
    fireEvent.click(btn());
    await waitFor(() => expect(vi.mocked(enableForgeRepoBots)).toHaveBeenCalledTimes(1));
    expect(vi.mocked(enableForgeRepoBots).mock.calls[0]?.[3]).toEqual(["review-pr"]);
  });
});

// @vitest-environment jsdom
// The drawer never re-enables a (repo, bot) pair already wired — a re-enable
// resets the bot's cron to the manifest default. It enables what is left and
// names what it left out; with nothing left it says so instead of Settings.
// Its done step claims only outcomes it saw, and offers Retry on a failure.
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";

import type { BotEntryWithSchema } from "@/api/bots";
import type { ForgeConnection, ForgeEnablePreview, ForgeTeamRepo } from "@/api/forgeConnections";

const state = vi.hoisted(() => ({ repos: [] as unknown[] }));
vi.mock("@/api/forgeConnections", async () => {
  const actual =
    await vi.importActual<typeof import("@/api/forgeConnections")>("@/api/forgeConnections");
  return {
    ...actual,
    listTeamForgeRepos: vi.fn(async () => state.repos),
    listForgeConnections: vi.fn(async () => [
      { id: "c1", provider: "gitlab", kind: "pat", status: "active" } as ForgeConnection,
    ]),
    listForgeIntegrations: vi.fn(async () => []),
    previewForgeEnable: vi.fn(),
    enableForgeRepoBots: vi.fn(),
  };
});
vi.mock("@/api/secrets", async () => {
  const actual = await vi.importActual<typeof import("@/api/secrets")>("@/api/secrets");
  return { ...actual, listTeamSecrets: vi.fn(async () => []) };
});

import { enableForgeRepoBots, previewForgeEnable } from "@/api/forgeConnections";
import { useBotsStore } from "@/store/bots";

import AddToRepoDrawer from "./AddToRepoDrawer";

const previewMock = vi.mocked(previewForgeEnable);
const enableMock = vi.mocked(enableForgeRepoBots);

const reviewBot = {
  name: "review-pr",
  display_name: "Revi",
  invocations: [
    { kind: "forge", forge: { event: "merge_request" } },
    { kind: "schedule", schedule: { suggested_cron: "0 7 * * 1-5" } },
  ],
} as unknown as BotEntryWithSchema;
const otherBot = {
  name: "triage",
  display_name: "Triage",
  invocations: [{ kind: "forge", forge: { event: "issue" } }],
} as unknown as BotEntryWithSchema;

const repo = (name: string, bots: string[]): ForgeTeamRepo =>
  ({
    connection_id: "c1",
    provider: "gitlab",
    repo_full_name: name,
    integration_id: bots.length ? `i-${name}` : "",
    bot_ids: bots,
    sync_issues_enabled: false,
  }) as ForgeTeamRepo;

const preview = (): ForgeEnablePreview => ({
  events_normalized: ["merge_request"],
  forge_native_events: ["merge_request"],
  scopes: {},
  secrets: [],
  commands: [],
  identity: { handle: "iterion-bot", provider: "gitlab", base_url: "https://pic.sg" },
  gates_merges: false,
  hook_base_url: "https://iterion.example",
  conflicts: [],
});

function renderAt(path: string, mode: "bot-first" | "repo-first" = "bot-first", repoKey?: string) {
  const loc = memoryLocation({ path, record: true });
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <Router hook={loc.hook} searchHook={loc.searchHook}>
        <AddToRepoDrawer
          mode={mode}
          teamID="t1"
          bot={mode === "bot-first" ? reviewBot : undefined}
          repoKey={repoKey}
        />
      </Router>
    </QueryClientProvider>,
  );
  return loc;
}

const enableButton = () => screen.getByRole("button", { name: /^Enable / }) as HTMLButtonElement;
const last = (h: string[] | undefined) => h?.[h.length - 1];

beforeAll(() => {
  class RO {
    observe() {}
    unobserve() {}
    disconnect() {}
  }
  vi.stubGlobal("ResizeObserver", RO);
});
beforeEach(() => {
  vi.clearAllMocks();
  useBotsStore.setState({ bots: [reviewBot, otherBot], loading: false, error: null });
  previewMock.mockResolvedValue(preview());
  enableMock.mockResolvedValue({
    integration_id: "i1",
    webhook_id: "w1",
    hook_id: "h1",
    managed_secret_id: "s1",
    bot_ids: ["review-pr"],
    created: true,
  });
});
afterEach(cleanup);

describe("AddToRepoDrawer — an already-added pair", () => {
  it("bot-first, back from the connect wizard: says already added, no Settings, no enable", async () => {
    state.repos = [repo("org/api", ["review-pr"])];
    renderAt("/bots/review-pr?add=1&repos=c1%3A%3Aorg%2Fapi");
    await screen.findByText("Already added");
    expect(screen.queryByLabelText(/Cron schedule for Revi/)).toBeNull();
    expect(screen.queryByRole("button", { name: "Review" })).toBeNull();
    expect(enableMock).not.toHaveBeenCalled();
  });

  it("bot-first: enables only the repository that does not serve the bot yet", async () => {
    state.repos = [repo("org/api", ["review-pr"]), repo("org/web", [])];
    renderAt("/bots/review-pr?add=1&addStep=review&repos=c1%3A%3Aorg%2Fapi,c1%3A%3Aorg%2Fweb");
    await screen.findByText(/Revi is already on org\/api/);
    await waitFor(() => expect(enableButton().disabled).toBe(false));
    fireEvent.click(enableButton());
    await waitFor(() => expect(enableMock).toHaveBeenCalledTimes(1));
    expect(enableMock.mock.calls[0]?.[2]).toBe("org/web");
  });

  it("repo-first: enables only the bots the repository does not serve yet", async () => {
    state.repos = [repo("org/api", ["review-pr"])];
    renderAt("/repos/x?add=1&addStep=review&bots=review-pr,triage", "repo-first", "c1::org/api");
    await screen.findByText(/review-pr is already on org\/api/);
    await waitFor(() => expect(enableButton().disabled).toBe(false));
    fireEvent.click(enableButton());
    await waitFor(() => expect(enableMock).toHaveBeenCalledTimes(1));
    expect(enableMock.mock.calls[0]?.[3]).toEqual(["triage"]);
  });

  it("target step: an already-added repo in the selection does not enable Next", async () => {
    state.repos = [repo("org/api", ["review-pr"])];
    renderAt("/bots/review-pr?add=1&addStep=target&repos=c1%3A%3Aorg%2Fapi");
    await screen.findByText("org/api");
    expect((screen.getByRole("button", { name: "Next" }) as HTMLButtonElement).disabled).toBe(true);
  });
});

describe("AddToRepoDrawer — the done step's claims", () => {
  it("reached by URL, claims no outcome", async () => {
    state.repos = [repo("org/api", [])];
    renderAt("/bots/review-pr?add=1&addStep=done&repos=c1%3A%3Aorg%2Fapi");
    await screen.findByText(/No enable ran in this window/);
    expect(screen.queryByText("enabled")).toBeNull();
    expect(screen.queryByText("Added")).toBeNull();
  });

  it("on a partial failure, Retry goes back to review with the failed repositories only", async () => {
    state.repos = [repo("org/api", []), repo("org/web", [])];
    enableMock.mockImplementation(async (_t, _c, name) => {
      if (name === "org/web") throw new Error("API error 500: boom");
      return { integration_id: "i1", webhook_id: "w", hook_id: "h", managed_secret_id: "s", bot_ids: ["review-pr"], created: true };
    });
    const loc = renderAt("/bots/review-pr?add=1&addStep=review&repos=c1%3A%3Aorg%2Fapi,c1%3A%3Aorg%2Fweb");
    await waitFor(() => expect(enableButton().disabled).toBe(false));
    fireEvent.click(enableButton());
    fireEvent.click(await screen.findByRole("button", { name: "Retry" }));
    const url = last(loc.history) ?? "";
    expect(url).toContain("addStep=review");
    expect(decodeURIComponent(url)).toContain("repos=c1::org/web");
    expect(decodeURIComponent(url)).not.toContain("org/api");
  });
});

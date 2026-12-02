// @vitest-environment jsdom
// The add-to-repo drawer provisions: its Enable writes the repo's bots, which
// registers the hook — and on a repo already enabled, MOVES it to the
// connection's pinned base. Its Review step therefore names the address the
// forge will be told to deliver to, from the same table the settings read.
// And Enable sends what the Settings step chose — cron, label filter, merge
// gate — which the retired bind wizard silently dropped.
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";

import type { BotEntryWithSchema } from "@/api/bots";
import type {
  ForgeConnection,
  ForgeEnablePreview,
  ForgeTeamRepo,
} from "@/api/forgeConnections";

vi.mock("@/api/forgeConnections", async () => {
  const actual =
    await vi.importActual<typeof import("@/api/forgeConnections")>("@/api/forgeConnections");
  return {
    ...actual,
    listTeamForgeRepos: vi.fn(async () => [
      {
        connection_id: "c1",
        provider: "gitlab",
        repo_full_name: "org/api",
        integration_id: "",
        bot_ids: [],
        sync_issues_enabled: false,
      } as ForgeTeamRepo,
    ]),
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

const preview = (over: Partial<ForgeEnablePreview> = {}): ForgeEnablePreview => ({
  events_normalized: ["merge_request"],
  forge_native_events: ["merge_request"],
  scopes: {},
  secrets: [],
  commands: [],
  identity: { handle: "iterion-bot", provider: "gitlab", base_url: "https://pic.sg" },
  gates_merges: true,
  hook_base_url: "https://iterion.fabrique.social.gouv.fr",
  conflicts: [],
  ...over,
});

const REPO = "c1%3A%3Aorg%2Fapi";

function renderDrawer(step: "settings" | "review") {
  const loc = memoryLocation({
    path: `/bots/review-pr?add=1&addStep=${step}&repos=${REPO}`,
    record: true,
  });
  render(
    <QueryClientProvider
      client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
    >
      <Router hook={loc.hook} searchHook={loc.searchHook}>
        <AddToRepoDrawer mode="bot-first" teamID="t1" bot={reviewBot} />
      </Router>
    </QueryClientProvider>,
  );
  return loc;
}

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
  useBotsStore.setState({ bots: [reviewBot], loading: false, error: null });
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

const enableButton = () => screen.getByRole("button", { name: /^Enable / }) as HTMLButtonElement;

describe("AddToRepoDrawer — the Review step names where the hook will be delivered", () => {
  it("prints the address the enable will register", async () => {
    previewMock.mockResolvedValue(preview());
    renderDrawer("review");

    await screen.findByText("Will deliver to:");
    screen.getByText("https://iterion.fabrique.social.gouv.fr/api/webhooks/gitlab/…");
  });

  it("warns instead when the deployment has no public URL", async () => {
    previewMock.mockResolvedValue(preview({ hook_base_url: "" }));
    renderDrawer("review");

    await screen.findByText(/no address — this deployment has no public URL/);
    expect(screen.queryByText(/api\/webhooks\/gitlab/)).toBeNull();
    expect(screen.getByRole("link", { name: "the connection" }).getAttribute("href")).toBe(
      "/integrations",
    );
  });

  it("warns, quoting it, when the base is not an absolute http(s) URL", async () => {
    previewMock.mockResolvedValue(preview({ hook_base_url: "/hooks" }));
    renderDrawer("review");

    await screen.findByText(
      /no address — "\/hooks" is not an absolute http\(s\) URL \(auth\.publicUrl \/ ITERION_PUBLIC_URL\)/,
    );
    expect(screen.queryByText("/hooks/api/webhooks/gitlab/…")).toBeNull();
  });

  it("refuses Enable, saying why, when the preview could not be read", async () => {
    previewMock.mockRejectedValue(new Error("API error 502: upstream"));
    renderDrawer("review");

    await screen.findByText(
      /What enabling this bot would provision could not be read \(API error 502: upstream\) — Enable stays out until it can\./,
    );
    expect(enableButton().disabled).toBe(true);
    fireEvent.click(enableButton());
    expect(enableMock).not.toHaveBeenCalled();
    expect(screen.queryByText(/Will deliver to:/)).toBeNull();
  });

  it("says nothing about an address a server that reports none never gave", async () => {
    previewMock.mockResolvedValue(preview({ hook_base_url: undefined as unknown as string }));
    renderDrawer("review");

    await screen.findByText("Will subscribe to");
    expect(screen.queryByText("Will deliver to:")).toBeNull();
    expect(screen.queryByText(/no address/)).toBeNull();
  });

  it("names the forge token Enable pins as the connection's, never a team secret to bind", async () => {
    // The team holds no secret by that name (listTeamSecrets answers []):
    // Enable pins the connection's own token under it, so nothing is missing.
    previewMock.mockResolvedValue(preview({ secrets: [{ bot_id: "review-pr", secret: "forge_token" }] }));
    renderDrawer("review");

    await screen.findByText(/this connection's token, pinned by Enable/);
    expect(screen.queryByText(/not found in team secrets/)).toBeNull();
    expect(screen.queryByRole("link", { name: "bind it" })).toBeNull();
  });
});

describe("AddToRepoDrawer — Enable sends what Settings chose", () => {
  it("carries the cron, the label filter and the merge gate to the enable call", async () => {
    previewMock.mockResolvedValue(preview());
    renderDrawer("settings");

    // The cron of the scheduled bot, edited from its manifest default.
    const cron = await screen.findByLabelText(/Cron schedule for Revi/);
    fireEvent.change(cron, { target: { value: "0 9 * * 1" } });
    // A label filter for this new repo.
    const labels = await screen.findByLabelText("Start only on these issue labels");
    fireEvent.change(labels, { target: { value: "bug" } });
    fireEvent.keyDown(labels, { key: "Enter" });
    // The posture of a repo integrated here for the first time.
    fireEvent.click(await screen.findByRole("radio", { name: /Advisory only/ }));

    fireEvent.click(screen.getByRole("button", { name: "Review" }));
    await screen.findByText("Will deliver to:");
    await waitFor(() => expect(enableButton().disabled).toBe(false));
    fireEvent.click(enableButton());

    await waitFor(() => expect(enableMock).toHaveBeenCalledTimes(1));
    expect(enableMock).toHaveBeenCalledWith(
      "t1",
      "c1",
      "org/api",
      ["review-pr"],
      { "review-pr": "0 9 * * 1" },
      { gate_enabled: "false" },
      ["bug"],
    );
    await screen.findByText("Back to setup");
  });

  it("sends the manifest's cron and no pin when nothing was changed", async () => {
    previewMock.mockResolvedValue(preview());
    renderDrawer("review");

    await screen.findByText("Will deliver to:");
    await waitFor(() => expect(enableButton().disabled).toBe(false));
    fireEvent.click(enableButton());

    await waitFor(() => expect(enableMock).toHaveBeenCalledTimes(1));
    expect(enableMock).toHaveBeenCalledWith(
      "t1",
      "c1",
      "org/api",
      ["review-pr"],
      { "review-pr": "0 7 * * 1-5" },
      undefined,
      undefined,
    );
  });
});

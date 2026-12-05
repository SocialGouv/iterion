// @vitest-environment jsdom
// The Bots list in cloud: the team's own bots apart from the catalog, each
// card with its setup chip from the team's summary — and no chip at all when
// the summary is not there, never a guessed one.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";

import type { BotEntryWithSchema } from "@/api/bots";
import { setupMatchMedia } from "@/__tests__/a11y/axeHelpers";

vi.mock("@/api/botSetup", async () => {
  const actual = await vi.importActual<typeof import("@/api/botSetup")>("@/api/botSetup");
  return { ...actual, getBotSetupSummary: vi.fn() };
});
vi.mock("@/auth/AuthContext", async () => {
  const actual = await vi.importActual<typeof import("@/auth/AuthContext")>("@/auth/AuthContext");
  const auth = () => ({ activeTeamID: "t1", user: { id: "u1" }, orgs: [] });
  return { ...actual, useAuth: auth, useMaybeAuth: auth };
});

import { getBotSetupSummary } from "@/api/botSetup";
import { useBotsStore } from "@/store/bots";
import { useServerInfoStore } from "@/store/serverInfo";

import BotsView from "./index";

setupMatchMedia();

const summaryMock = vi.mocked(getBotSetupSummary);

const bot = (name: string, origin: BotEntryWithSchema["origin"]): BotEntryWithSchema => ({
  name,
  path: "",
  origin,
  is_bundle: true,
  category: "verify",
});
const BOTS = [
  bot("triage-bot", "tenant"),
  bot("draft-bot", "tenant"),
  bot("pr-reviewer", "catalog"),
  bot("feed-watch", "catalog"),
];

function mount() {
  const loc = memoryLocation({ path: "/bots" });
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <Router hook={loc.hook}>
        <BotsView />
      </Router>
    </QueryClientProvider>,
  );
}

const card = (name: string) =>
  screen.getByRole("button", { name: new RegExp(`^${name}`) }).closest("li") as HTMLElement;

beforeEach(() => {
  vi.clearAllMocks();
  useServerInfoStore.setState({
    info: { mode: "cloud", bot_editing_enabled: true } as never,
  });
  useBotsStore.setState({
    bots: BOTS,
    loading: false,
    error: null,
    fetch: vi.fn(async () => {}),
    refetch: vi.fn(async () => {}),
  } as never);
});
afterEach(cleanup);

describe("Bots list (cloud) — sections and setup chips", () => {
  it("lists the team's bots apart from the catalog", async () => {
    summaryMock.mockResolvedValue({ team_id: "t1", observed_at: "", bots: {} });
    mount();
    const team = await screen.findByRole("region", { name: "Team bots" });
    const catalog = screen.getByRole("region", { name: "Catalog" });
    expect(within(team).queryByText("triage-bot")).not.toBeNull();
    expect(within(team).queryByText("pr-reviewer")).toBeNull();
    expect(within(catalog).queryByText("pr-reviewer")).not.toBeNull();
  });

  it("chips each bot from the summary", async () => {
    summaryMock.mockResolvedValue({
      team_id: "t1",
      observed_at: "",
      bots: {
        "triage-bot": { overall: "missing", attention_count: 2, configured: true, partial: [] },
        "draft-bot": { overall: "missing", attention_count: 4, configured: false, partial: [] },
        "pr-reviewer": { overall: "ok", attention_count: 0, configured: true, partial: [] },
        "feed-watch": { overall: "missing", attention_count: 3, configured: false, partial: [] },
      },
    });
    mount();
    await waitFor(() => expect(within(card("triage-bot")).queryByText(/Needs attention \(2\)/)).not.toBeNull());
    expect(within(card("draft-bot")).queryByText(/Not set up/)).not.toBeNull();
    const wired = within(card("pr-reviewer")).getByText(/Wired/);
    expect(wired.getAttribute("title")).toMatch(/Secrets and funding are checked on the bot page/);
    expect(within(card("pr-reviewer")).queryByText(/Ready/)).toBeNull();
    // A catalog bot nobody wired says nothing.
    expect(within(card("feed-watch")).queryByText(/Not set up|Wired|Needs attention/)).toBeNull();
  });

  it("shows no chip at all when the summary request fails", async () => {
    summaryMock.mockRejectedValue(new Error("API error 500: store down"));
    mount();
    await waitFor(() => expect(summaryMock).toHaveBeenCalled());
    await screen.findByRole("region", { name: "Team bots" });
    await new Promise((r) => setTimeout(r, 0));
    for (const name of ["triage-bot", "draft-bot", "pr-reviewer", "feed-watch"]) {
      expect(within(card(name)).queryByText(/Not set up|Wired|Needs attention/)).toBeNull();
    }
  });
});

// A title match must survive both category and ownership grouping.
it("ranks an exact catalog title above a team description in another category", async () => {
  summaryMock.mockResolvedValue({ team_id: "t1", observed_at: "", bots: {} });
  useBotsStore.setState({ bots: [
    { ...bot("team-helper", "tenant"), category: "build", description: "Works with Revi" },
    { ...bot("revi-converse", "catalog"), category: "steer", display_name: "Revi (converse)" },
    { ...bot("review-pr", "catalog"), category: "verify", display_name: "Revi" },
  ] });
  mount();
  fireEvent.change(screen.getByLabelText("Search bots"), { target: { value: "revi" } });
  const results = screen.getByRole("region", { name: "Search results" });
  const cards = within(results).getAllByRole("listitem");
  expect(cards[0]!.textContent).toContain("review-pr");
  expect(cards[1]!.textContent).toContain("revi-converse");
  expect(cards[2]!.textContent).toContain("team-helper");
  expect(screen.queryByRole("region", { name: "Team bots" })).toBeNull();
  fireEvent.change(screen.getByLabelText("Search bots"), { target: { value: "" } });
  expect(screen.getByRole("region", { name: "Team bots" })).toBeTruthy();
});

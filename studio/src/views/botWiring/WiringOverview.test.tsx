// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";
import { listForgeIntegrations, type ForgeIntegration } from "@/api/forgeConnections";
import { listWebhooks, type WebhookConfig } from "@/api/webhooks";
import { listTriggers } from "@/api/triggers";
import { useServerInfoStore } from "@/store/serverInfo";
import WiringOverview from "./WiringOverview";

vi.mock("@/auth/AuthContext", () => ({ useAuth: () => ({ user: { id: "reader" } }) }));
vi.mock("@/api/forgeConnections", async () => ({ ...await vi.importActual<typeof import("@/api/forgeConnections")>("@/api/forgeConnections"), listForgeIntegrations: vi.fn() }));
vi.mock("@/api/schedules", () => ({ listTeamSchedules: vi.fn(async () => []) }));
vi.mock("@/api/webhooks", () => ({ listWebhooks: vi.fn(async () => []) }));
vi.mock("@/api/triggers", () => ({ listTriggers: vi.fn(async () => []) }));
afterEach(() => { cleanup(); vi.clearAllMocks(); vi.mocked(listWebhooks).mockResolvedValue([]); });
const rows = ["a", "b"].map((id) => ({ id, webhook_id: `w-${id}`, hook_id: `h-${id}`, created_at: "2026-12-05", connection_id: `c-${id}`, repo_full_name: `org/${id}`, provider: "github", bot_ids: ["review-pr"], events_normalized: ["pr"], launch_vars: { review_tier: id === "a" ? "audit" : "guard" } }) as ForgeIntegration);
function mount(path = "/integrations?tab=wiring&bot=review-pr", triggersEnabled = false) {
  useServerInfoStore.setState({ info: { triggers_enabled: triggersEnabled } as never });
  const location = memoryLocation({ path });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(<Router hook={location.hook} searchHook={location.searchHook}><QueryClientProvider client={client}><WiringOverview teamID="team" canManage={false} /></QueryClientProvider></Router>);
}
describe("wiring inventory", () => {
  it.each([null, undefined])("handles absent webhook bot lists (%s) in both groupings and filters", async (botIDs) => {
    vi.mocked(listForgeIntegrations).mockResolvedValue(rows);
    // Connector ingress serializes nil slices as null despite the client type.
    vi.mocked(listWebhooks).mockResolvedValue([
      { id: "ingress", name: "Connector ingress", enabled: true, bot_ids: botIDs },
      { id: "default", name: "Default bot webhook", enabled: true, bot_ids: botIDs, default_bot_id: "review-pr" },
      { id: "wildcard", name: "Wildcard webhook", enabled: true, bot_ids: botIDs, wildcard_bots: true },
    ] as unknown as WebhookConfig[]);
    mount("/integrations?tab=wiring");
    await screen.findByText("org/a");
    fireEvent.click(screen.getByText("Related resources"));
    await screen.findByText("Connector ingress · Webhook active");
    expect(screen.getAllByRole("link", { name: "Manage webhook" })).toHaveLength(3);
    fireEvent.change(screen.getByLabelText("Group bot wiring"), { target: { value: "bot" } });
    fireEvent.change(screen.getByLabelText("Filter wiring by bot"), { target: { value: "review-pr" } });
    expect(screen.getAllByRole("link", { name: "Manage webhook" }).map((l) => l.getAttribute("href"))).toEqual([
      "/integrations?tab=webhooks&webhook=default", "/integrations?tab=webhooks&webhook=wildcard",
    ]);
  });
  it("handles empty installation slices without inventing bot bindings", async () => {
    vi.mocked(listForgeIntegrations).mockResolvedValue([{ ...rows[0], bot_ids: null, events_normalized: null }] as unknown as ForgeIntegration[]);
    mount("/integrations?tab=wiring");
    await screen.findByText("org/a");
    expect(screen.getByText(/no events declared/)).toBeTruthy();
    fireEvent.change(screen.getByLabelText("Group bot wiring"), { target: { value: "bot" } });
    expect(screen.queryByRole("link", { name: "Open wiring" })).toBeNull();
  });
  it("reports unavailable subscription audit instead of offering an empty history", async () => {
    vi.mocked(listForgeIntegrations).mockResolvedValue([]);
    vi.mocked(listTriggers).mockResolvedValue([{ id: "sub-a", bot_id: "review-pr", invocation: "forge", enabled: true, match: { kinds: ["issue"] } }]);
    mount("/integrations?tab=wiring&bot=review-pr", true);
    fireEvent.click(screen.getByText("Related resources"));
    const link = await screen.findByRole("link", { name: "Manage subscription" });
    expect(link.getAttribute("href")).toBe("/triggers?tab=automations&subscription=sub-a");
    expect(screen.getByText("Subscription audit is not available yet.")).toBeTruthy();
    expect(screen.queryByText("Resource audit")).toBeNull();
  });
  it("offers the same exact installation links from repository and bot groupings", async () => {
    vi.mocked(listForgeIntegrations).mockResolvedValue(rows); mount();
    await screen.findByText("org/a");
    const hrefs = () => screen.getAllByRole("link", { name: "Open wiring" }).map((l) => l.getAttribute("href"));
    expect(hrefs()).toEqual(["/repos/c-a%3A%3Aorg%2Fa?installation=a&bot=review-pr", "/repos/c-b%3A%3Aorg%2Fb?installation=b&bot=review-pr"]);
    fireEvent.change(screen.getByLabelText("Group bot wiring"), { target: { value: "bot" } });
    expect(hrefs()).toHaveLength(2);
    expect(screen.getAllByText(/Installation settings shared/)).toHaveLength(2);
  });
  it("does not present a failed inventory as no installations", async () => {
    vi.mocked(listForgeIntegrations).mockRejectedValue(new Error("offline")); mount();
    await waitFor(() => expect(screen.getByText(/Installations : inventory unavailable/)).toBeTruthy());
    expect(screen.queryByText(/No repository installation/)).toBeNull();
  });
  it("keeps an unknown bot selection without silently substituting another bot", async () => {
    vi.mocked(listForgeIntegrations).mockResolvedValue(rows); mount("/integrations?tab=wiring&bot=missing");
    await screen.findByText("No repository installation matches this selection.");
    expect(screen.queryByRole("link", { name: "Open wiring" })).toBeNull();
    expect((screen.getByLabelText("Filter wiring by bot") as HTMLSelectElement).value).toBe("missing");
  });
});

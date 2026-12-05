// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";
import { listForgeIntegrations, type ForgeIntegration } from "@/api/forgeConnections";
import { useServerInfoStore } from "@/store/serverInfo";
import WiringOverview from "./WiringOverview";

vi.mock("@/auth/AuthContext", () => ({ useAuth: () => ({ user: { id: "reader" } }) }));
vi.mock("@/api/forgeConnections", async () => ({ ...await vi.importActual<typeof import("@/api/forgeConnections")>("@/api/forgeConnections"), listForgeIntegrations: vi.fn() }));
vi.mock("@/api/schedules", () => ({ listTeamSchedules: vi.fn(async () => []) }));
vi.mock("@/api/webhooks", () => ({ listWebhooks: vi.fn(async () => []) }));
vi.mock("@/api/triggers", () => ({ listTriggers: vi.fn(async () => []) }));
afterEach(() => { cleanup(); vi.clearAllMocks(); });
const rows = ["a", "b"].map((id) => ({ id, webhook_id: `w-${id}`, hook_id: `h-${id}`, created_at: "2026-12-05", connection_id: `c-${id}`, repo_full_name: `org/${id}`, provider: "github", bot_ids: ["review-pr"], events_normalized: ["pr"], launch_vars: { review_tier: id === "a" ? "audit" : "guard" } }) as ForgeIntegration);
function mount(path = "/integrations?tab=wiring&bot=review-pr") {
  useServerInfoStore.setState({ info: { triggers_enabled: false } as never });
  const location = memoryLocation({ path });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(<Router hook={location.hook} searchHook={location.searchHook}><QueryClientProvider client={client}><WiringOverview teamID="team" canManage={false} /></QueryClientProvider></Router>);
}
describe("wiring inventory", () => {
  it("offers the same exact installation links from repository and bot groupings", async () => {
    vi.mocked(listForgeIntegrations).mockResolvedValue(rows); mount();
    await screen.findByText("org/a");
    const hrefs = () => screen.getAllByRole("link", { name: "Ouvrir le branchement" }).map((l) => l.getAttribute("href"));
    expect(hrefs()).toEqual(["/repos/c-a%3A%3Aorg%2Fa?installation=a&bot=review-pr", "/repos/c-b%3A%3Aorg%2Fb?installation=b&bot=review-pr"]);
    fireEvent.change(screen.getByLabelText("Lecture des branchements"), { target: { value: "bot" } });
    expect(hrefs()).toHaveLength(2);
    expect(screen.getAllByText(/Réglages d’installation partagés/)).toHaveLength(2);
  });
  it("does not present a failed inventory as no installations", async () => {
    vi.mocked(listForgeIntegrations).mockRejectedValue(new Error("offline")); mount();
    await waitFor(() => expect(screen.getByText(/Installations : inventaire indisponible/)).toBeTruthy());
    expect(screen.queryByText(/Aucune installation de dépôt/)).toBeNull();
  });
  it("keeps an unknown bot selection without silently substituting another bot", async () => {
    vi.mocked(listForgeIntegrations).mockResolvedValue(rows); mount("/integrations?tab=wiring&bot=missing");
    await screen.findByText("Aucune installation de dépôt pour cette sélection.");
    expect(screen.queryByRole("link", { name: "Ouvrir le branchement" })).toBeNull();
    expect((screen.getByLabelText("Filtrer les branchements par bot") as HTMLSelectElement).value).toBe("missing");
  });
});

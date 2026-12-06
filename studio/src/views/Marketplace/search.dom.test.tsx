// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";
import { setupMatchMedia } from "@/__tests__/a11y/axeHelpers";
import { listMarketplace } from "@/api/marketplace";
import MarketplaceView from "./index";

vi.mock("@/auth/AuthContext", () => ({ useAuth: () => ({ status: "anonymous" }) }));
vi.mock("@/api/marketplace", async () => ({
  ...await vi.importActual<typeof import("@/api/marketplace")>("@/api/marketplace"),
  getMarketplaceConfig: vi.fn(async () => ({})),
  listMarketplace: vi.fn(async () => [
    { slug: "popular", name: "helper", kind: "bot", display_name: "Helper", description: "Calls Revi", installs: 999 },
    { slug: "prefix", name: "revi-converse", kind: "bot", display_name: "Revi (converse)", installs: 50 },
    { slug: "exact", name: "review-plugin", kind: "plugin", display_name: "Revi", categories: ["skill", "mcp"], installs: 1 },
  ]),
}));
setupMatchMedia();
afterEach(() => { cleanup(); vi.clearAllMocks(); });

it("ranks titles across kinds, shows each result once, and honors an explicit sort", async () => {
  const location = memoryLocation({ path: "/marketplace" });
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
    <Router hook={location.hook} searchHook={location.searchHook}><MarketplaceView /></Router>
  </QueryClientProvider>);
  fireEvent.change(screen.getByLabelText("Search marketplace"), { target: { value: "revi" } });
  await screen.findByText("Search results · title matches first");
  const results = () => screen.getAllByRole("listitem").map((el) => el.textContent);
  expect(results()).toHaveLength(3);
  expect(results()[0]).toContain("ReviPlugin");
  expect(results()[1]).toContain("Revi (converse)");
  expect(results()[2]).toContain("Helper");
  await waitFor(() => expect(listMarketplace).toHaveBeenLastCalledWith("revi", "", "", "popular"));
  fireEvent.change(screen.getByLabelText("Sort entries"), { target: { value: "popular" } });
  await waitFor(() => expect(results()[0]).toContain("Helper"));
  expect(screen.getByText("Search results")).toBeTruthy();
  fireEvent.change(screen.getByLabelText("Search marketplace"), { target: { value: "" } });
  await screen.findByText("Featured");
});

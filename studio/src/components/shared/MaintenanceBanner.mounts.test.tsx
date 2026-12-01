// @vitest-environment jsdom
import { Suspense } from "react";
import type { ComponentType } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";

import type { ServerInfo } from "@/api/types";
import { setupMatchMedia } from "@/__tests__/a11y/axeHelpers";
import { useServerInfoStore } from "@/store/serverInfo";
import { useUIStore } from "@/store/ui";

// Every shell a signed-in user lands in mounts the maintenance banner: the
// full studio (AppShell, focus mode included), the restricted shell of a
// team-less account and the config_editor shell.

setupMatchMedia();

const getMaintenanceNotice = vi.fn();
vi.mock("@/api/maintenance", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/api/maintenance")>();
  return { ...actual, getMaintenanceNotice: () => getMaintenanceNotice() };
});
vi.mock("@/auth/AuthContext", () => ({
  useAuth: () => ({ user: { email: "r@example.test" }, signOut: vi.fn(), activeTeamID: null, activeTeam: null }),
}));
vi.mock("@/views/Marketplace", () => ({ default: () => <h1>Marketplace</h1> }));
vi.mock("./Sidebar", () => ({ default: () => <nav aria-label="sidebar" /> }));
vi.mock("./ContextualHeaderBar", () => ({ default: () => <div /> }));
vi.mock("@/components/ChatDock/AssistantProvider", () => ({ useAssistantReservedWidthPx: () => 0 }));

import AppShell from "./AppShell";
import RestrictedShell from "@/views/RestrictedShell";
import ConfigEditorShell from "@/views/ConfigEditorShell";

function AppShellWithContent() {
  return (
    <AppShell>
      <p>content</p>
    </AppShell>
  );
}

function renderShell(Shell: ComponentType) {
  const loc = memoryLocation({ path: "/studio" });
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <Router hook={loc.hook}>
        <Router base="/studio">
          <Suspense fallback={null}>
            <Shell />
          </Suspense>
        </Router>
      </Router>
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  getMaintenanceNotice.mockReset();
  getMaintenanceNotice.mockResolvedValue({
    fence_launches: true,
    since: "2026-12-01T10:00:00Z",
    reason: "fenêtre de migration",
  });
  useServerInfoStore.setState({ info: { mode: "cloud", auth_required: true } as ServerInfo });
});
afterEach(() => {
  cleanup();
  useServerInfoStore.setState({ info: null });
  useUIStore.setState({ expanded: false });
});

describe("every signed-in shell mounts the maintenance banner", () => {
  for (const [name, Shell, expanded] of [
    ["AppShell", AppShellWithContent, false],
    ["AppShell in focus mode", AppShellWithContent, true],
    ["RestrictedShell", RestrictedShell, false],
    ["ConfigEditorShell", ConfigEditorShell, false],
  ] as const) {
    it(`${name} shows the armed fence`, async () => {
      useUIStore.setState({ expanded });
      renderShell(Shell);
      const banner = await screen.findByTestId("maintenance-banner");
      expect(banner.textContent).toContain("Motif : fenêtre de migration");
    });
  }
});

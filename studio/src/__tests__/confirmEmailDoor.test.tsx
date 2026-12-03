// @vitest-environment jsdom
// The email-change link lands on /auth/email/confirm, a door that
// authenticates on the token in its URL: it must open for a signed-out
// browser and a signed-in one alike — the signed-in shell must not swallow
// the address into /studio, which would destroy the only copy of the token —
// and nothing is redeemed before the user confirms.
import { Suspense, type ReactNode } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";

vi.mock("@/components/shared/AppShell", () => ({ default: ({ children }: { children: ReactNode }) => <Suspense fallback={null}>{children}</Suspense> }));
vi.mock("@/components/shared/GlobalCommandPalette", () => ({ default: () => null }));
vi.mock("@/components/shared/Toast", () => ({ default: () => null }));
vi.mock("@/views/SettingsDialog", () => ({ default: () => null }));
vi.mock("@/components/shared/CloudReloginModal", () => ({ default: () => null }));
vi.mock("@/components/ChatDock/ChatDock", () => ({ default: () => null, AssistantDockCrashed: () => null }));
vi.mock("@/components/Home/HomeView", () => ({ default: () => <h1>Signed-in home</h1> }));
vi.mock("@/views/CloudLanding", () => ({ default: () => <h1>Public cloud home</h1>, PublicTopBar: () => null }));
vi.mock("@/views/RestrictedShell", () => ({ default: () => null }));
vi.mock("@/views/ConfigShare", () => ({ default: () => null }));
vi.mock("@/views/Marketplace", () => ({ default: () => null }));
vi.mock("@/hooks/useProjectSwitchListener", () => ({ useProjectSwitchListener: () => undefined }));
vi.mock("@/hooks/useProjectScopeSync", () => ({ useProjectScopeSync: () => undefined }));
vi.mock("@/hooks/useDesktop", () => ({ useDesktop: () => ({ ready: true, isDesktop: false }) }));

import App from "@/App";
import { cancelScheduledRefresh } from "@/api/client";
import { useServerInfoStore } from "@/store/serverInfo";
import type { ServerInfo } from "@/api/types";

const account = {
  user: { id: "u", email: "old@example.test", status: "active", is_super_admin: false },
  orgs: [{ org_id: "o1", org_name: "O1", org_slug: "o1", org_role: "member", teams: [{ team_id: "t1", team_name: "T1", team_slug: "t1", role: "member" }] }],
  active_org_id: "o1", active_team_id: "t1", active_role: "member",
  session_lineage: "L0",
};

let signedIn: boolean;
let calls: string[];

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

beforeEach(() => {
  localStorage.clear();
  calls = [];
  useServerInfoStore.setState({ info: { mode: "cloud", auth_required: true } as ServerInfo });
  vi.stubGlobal("fetch", vi.fn(async (input: string | URL | Request, init?: RequestInit) => {
    const path = String(input).split("?")[0] ?? "";
    calls.push(`${init?.method ?? "GET"} ${path}`);
    if (path === "/api/server/info") return json({ auth_required: true, mode: "cloud" });
    if (path === "/api/auth/providers") return json({ signup_mode: "invite_only", providers: [] });
    if (path === "/api/auth/me") return signedIn ? json(account) : json({ error: "authentication required" }, 401);
    if (path === "/api/auth/email/confirm") return json({ email: "new@example.test" });
    if (path.startsWith("/api/")) return json({});
    throw new Error(`unexpected ${path}`);
  }));
});

afterEach(() => {
  cancelScheduledRefresh();
  cleanup();
  localStorage.clear();
  vi.unstubAllGlobals();
});

for (const state of ["signed out", "signed in"] as const) {
  it(`opens the confirmation door ${state}, and redeems only on the click`, async () => {
    signedIn = state === "signed in";
    window.history.replaceState({}, "", "/auth/email/confirm?token=iae_change-token");
    render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><App /></QueryClientProvider>);
    const button = await screen.findByRole("button", { name: "Confirm new address" }, { timeout: 8000 });
    await act(async () => { await new Promise((r) => setTimeout(r, 50)); });
    expect(window.location.pathname).toBe("/auth/email/confirm");
    expect(calls).not.toContain("POST /api/auth/email/confirm");

    button.click();
    await screen.findByText("Your email is now new@example.test.", {}, { timeout: 8000 });
    expect(calls.filter((c) => c === "POST /api/auth/email/confirm")).toHaveLength(1);
    if (signedIn) {
      await screen.findByRole("button", { name: "Back to account settings" });
    } else {
      await waitFor(() => expect(screen.getByRole("button", { name: "Sign in with your new email" })).toBeTruthy());
    }
  }, 20000);
}

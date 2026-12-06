// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Router, Route } from "wouter";
import WorkspaceView from "./index";
import { botWorkspaceHref } from "./context";
import { beginRowRequest, noteRunRowBirth, expectedBirthFor } from "@/lib/lostRuns";

const mock = vi.hoisted(() => ({ request: vi.fn() }));
vi.mock("@/api/client", () => ({ request: mock.request }));
vi.mock("@/auth/AuthContext", () => ({ useAuth: () => ({ activeTeamID: "t1", user: { id: "u1" }, activeTeam: { team_name: "Team" } }) }));
vi.mock("@/store/bots", () => ({ useBotsStore: <T,>(select: (s: { bots: never[]; fetch: () => Promise<void> }) => T) => select({ bots: [], fetch: async () => {} }) }));

let client: QueryClient;
function showRun(id: string, birth: string) {
  mock.request.mockResolvedValue({ team_id: "t1", bot: "feed-watch", target: "none", installations: [],
    runs: [{ id, birth_id: birth, name: id, workflow_name: "Digest", status: "finished", created_at: "2026-01-01T10:00:00Z" }], has_more: false, history_notice: "Recorded identities only." });
  window.history.replaceState(null, "", botWorkspaceHref({ team: "t1", bot: "feed-watch", target: "none", tab: "runs" }));
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(<Router><QueryClientProvider client={client}>
    <Route path="/bots/:name/workspace"><WorkspaceView /></Route>
    <Route path="/runs/:id"><div>Run console</div></Route>
  </QueryClientProvider></Router>);
}
beforeEach(() => vi.clearAllMocks());
afterEach(() => { cleanup(); client?.clear(); window.history.replaceState(null, "", "/"); });

it("opens the clicked incarnation even if another list has learned a replacement", async () => {
  const id = "workspace-replaced-run";
  showRun(id, "first-birth");
  const link = await screen.findByRole("link", { name: name => name.includes(id) });
  noteRunRowBirth("", id, "replacement-birth", beginRowRequest());
  fireEvent.click(link);
  await screen.findByText("Run console");
  expect(expectedBirthFor(`/api/runs/${id}`)).toBe("first-birth");
});

it.each([["first-birth", "first-birth"], ["", "historical"], ["birth&x=?/+", "birth&x=?/+"]])("carries birth %s when opened in a fresh document", async (birth, expected) => {
  const id = `workspace-new-document-${expected}`;
  showRun(id, birth);
  const link = await screen.findByRole("link", { name: name => name.includes(id) });
  const href = link.getAttribute("href");
  expect(href).not.toBeNull();
  cleanup();
  window.history.replaceState(null, "", href ?? "/");
  vi.resetModules();
  const fresh = await import("@/lib/lostRuns");
  expect(fresh.expectedBirthFor(`/api/runs/${encodeURIComponent(id)}`)).toBe(expected);
});

// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";
import { useActiveRepoStore } from "@/store/activeRepo";
import { useBotsStore } from "@/store/bots";
import { useServerInfoStore } from "@/store/serverInfo";
import { listTeamForgeRepos } from "@/api/forgeConnections";
import { FeatureUnavailableError } from "@/api/client";
import { setupMatchMedia } from "@/__tests__/a11y/axeHelpers";
import IntegrationsPage from "./IntegrationsPage";

const mocks = vi.hoisted(() => ({ team: "domifa", manage: false }));
vi.mock("@/auth/AuthContext", () => ({ useAuth: () => ({ user: { id: "reader" }, activeTeam: { team_id: mocks.team, team_name: mocks.team } }) }));
vi.mock("@/hooks/useCanManageTeam", () => ({ useCanManageTeam: () => mocks.manage }));
vi.mock("@/api/forgeConnections", async () => ({
  ...await vi.importActual<typeof import("@/api/forgeConnections")>("@/api/forgeConnections"),
  listTeamForgeRepos: vi.fn(async (team: string) => team === "domifa" ? [
    { connection_id: "gh", repo_full_name: "org/domifa", provider: "github", integration_id: "i-gh", bot_ids: ["review-pr"] },
    { connection_id: "gl", repo_full_name: "org/domifa", provider: "gitlab", integration_id: "i-gl", bot_ids: ["review-pr"] },
  ] : []),
  listForgeIntegrations: vi.fn(async (team: string) => team === "domifa" ? [
    { id: "i-gh", connection_id: "gh", repo_full_name: "org/domifa", provider: "github", bot_ids: ["review-pr"], webhook_id: "w-gh" },
    { id: "i-gl", connection_id: "gl", repo_full_name: "org/domifa", provider: "gitlab", bot_ids: ["review-pr"], webhook_id: "w-gl" },
  ] : []),
  listForgeConnections: vi.fn(async () => [
    { id: "gh", provider: "github", account_login: "same", status: "active" },
    { id: "empty-gl", provider: "gitlab", account_login: "same", status: "active" },
    { id: "gl", provider: "gitlab", account_login: "same", status: "active" },
  ]),
  listForgeOAuthApps: vi.fn(async () => []),
}));
vi.mock("@/api/schedules", () => ({ listTeamSchedules: vi.fn(async () => [
  { id: "s-gh", repo_integration_id: "i-gh", bot_id: "review-pr", repo_url: "github-repo" },
  { id: "s-gl", repo_integration_id: "i-gl", bot_id: "review-pr", repo_url: "gitlab-repo" },
]) }));
vi.mock("@/api/webhooks", () => ({ listWebhooks: vi.fn(async () => [
  { id: "w-gh", name: "GitHub hook", bot_ids: ["review-pr"] },
  { id: "w-gl", name: "GitLab hook", bot_ids: ["review-pr"] },
]) }));
vi.mock("@/api/orgGovernance", () => ({ listTeamProvisionApprovals: vi.fn(async () => []) }));
vi.mock("@/views/teams/tabs/WebhooksTab", () => ({ default: () => null }));
vi.mock("@/views/teams/tabs/BindingsTab", () => ({ default: () => null }));
vi.mock("@/views/teams/tabs/SecretsTab", () => ({ default: () => null }));
vi.mock("./ModelProvidersTab", () => ({ default: () => null }));
vi.mock("./ProjectBoardTab", () => ({ default: () => null }));
vi.mock("./ConnectionsTab", () => ({ default: () => null }));
setupMatchMedia();
Element.prototype.scrollIntoView = vi.fn();
beforeEach(() => {
  mocks.team = "domifa";
  mocks.manage = false;
  useActiveRepoStore.getState().reset();
  localStorage.clear();
  useServerInfoStore.setState({ info: { mode: "cloud" } as never });
  useBotsStore.setState({ bots: [{ name: "review-pr", path: "", display_name: "Revi" }], fetch: vi.fn(async () => {}) });
});
afterEach(() => { cleanup(); vi.clearAllMocks(); });
function mount(path = "/integrations") {
  const loc = memoryLocation({ path });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const tree = () => <Router hook={loc.hook} searchHook={loc.searchHook}><QueryClientProvider client={client}><IntegrationsPage /></QueryClientProvider></Router>;
  const view = render(tree());
  return { ...view, client, refresh: () => view.rerender(tree()) };
}
const wiringLinks = () => screen.queryAllByRole("link", { name: "Open wiring" }).map((link) => link.getAttribute("href"));
it("filters by exact connection+repo across tabs and clears the scope on a team switch", async () => {
  const view = mount();
  await waitFor(() => expect(wiringLinks()).toEqual(["/repos/gh%3A%3Aorg%2Fdomifa?installation=i-gh"]));
  fireEvent.change(screen.getByLabelText("Repository", { selector: "select" }), { target: { value: "gl::org/domifa" } });
  expect(useActiveRepoStore.getState().selection).toEqual({ kind: "repo", key: "gl::org/domifa" });
  expect(wiringLinks()).toEqual(["/repos/gl%3A%3Aorg%2Fdomifa?installation=i-gl"]);
  fireEvent.click(screen.getByText("Related resources", { selector: "summary" }));
  expect(await screen.findByText(/GitLab hook · Webhook/)).toBeTruthy();
  expect(screen.queryByText(/GitHub hook · Webhook/)).toBeNull();
  fireEvent.mouseDown(screen.getByRole("tab", { name: "Repositories" }), { button: 0, ctrlKey: false });
  const repo = await screen.findByRole("link", { name: "Settings for org/domifa" });
  expect(repo.getAttribute("href")).toBe("/repos/gl%3A%3Aorg%2Fdomifa?installation=i-gl");
  expect(screen.getByText("Connected accounts", { selector: "summary" }).closest("details")?.open).toBe(false);
  expect(screen.queryByText("Enabled repos")).toBeNull();
  expect(screen.queryByRole("button", { name: "Disconnect" })).toBeNull();
  fireEvent.mouseDown(screen.getByRole("tab", { name: "Bot wiring" }), { button: 0, ctrlKey: false });
  fireEvent.change(screen.getByLabelText("Repository", { selector: "select" }), { target: { value: "" } });
  await waitFor(() => expect(wiringLinks()).toHaveLength(2));
  mocks.team = "other"; view.refresh();
  await screen.findByText("No repository installation matches this selection.");
  expect(wiringLinks()).toHaveLength(0);
});
it("does not fall back to all repositories when the scope inventory fails", async () => {
  vi.mocked(listTeamForgeRepos).mockRejectedValueOnce(new Error("unavailable"));
  mount();
  await screen.findByText(/Repository scope unavailable/);
  expect(wiringLinks()).toHaveLength(0);
});

it("keeps a connection draft and the exact cached scope after a failed repository refetch", async () => {
  mocks.manage = true;
  const { client } = mount("/integrations?tab=forges&connected=gl");
  const input = await screen.findByLabelText("Forge base URL");
  fireEvent.change(input, { target: { value: "https://draft.example" } });
  await screen.findByRole("link", { name: "Settings for org/domifa" });
  fireEvent.change(screen.getByLabelText("Repository", { selector: "select" }), { target: { value: "gl::org/domifa" } });
  await waitFor(() => expect(screen.getByRole("link", { name: "Settings for org/domifa" }).getAttribute("href")).toContain("gl%3A%3Aorg%2Fdomifa?installation=i-gl"));
  vi.mocked(listTeamForgeRepos).mockRejectedValueOnce(new Error("temporary outage"));
  await act(async () => { await client.refetchQueries({ queryKey: ["team-forge-repos", "domifa"] }); });
  expect(screen.getByLabelText("Forge base URL")).toBe(input);
  expect((input as HTMLInputElement).value).toBe("https://draft.example");
  expect(screen.getByRole("link", { name: "Settings for org/domifa" }).getAttribute("href")).toContain("gl%3A%3Aorg%2Fdomifa?installation=i-gl");
  expect(await screen.findByText(/Showing the last loaded repository scope/)).toBeTruthy();
});

it("keeps OAuth account management available when repository filtering is unsupported", async () => {
  mocks.manage = true;
  vi.mocked(listTeamForgeRepos).mockRejectedValueOnce(new FeatureUnavailableError("repositories"));
  mount("/integrations?connected=gl");
  await screen.findByLabelText("Forge base URL");
  await screen.findByText(/Repository filtering is unavailable on this server/);
  expect(screen.getByText("Connected accounts", { selector: "summary" }).closest("details")?.open).toBe(true);
  expect(screen.queryByRole("link", { name: "Settings for org/domifa" })).toBeNull();
});

it.each(["connected=gl", "installed=app-gl"])("keeps account return %s visible", async (query) => {
  mount(`/integrations?${query}`);
  await screen.findByRole("link", { name: "Settings for org/domifa" });
  expect(screen.getByRole("tab", { name: "Repositories" }).getAttribute("aria-selected")).toBe("true");
  expect(screen.getByText("Connected accounts", { selector: "summary" }).closest("details")?.open).toBe(true);
});
it("preserves the manual setup anchor while explicit tabs still win", async () => {
  window.history.replaceState({}, "", "/integrations#connect-forge-form");
  const first = mount();
  await screen.findByRole("link", { name: "Settings for org/domifa" });
  expect(screen.getByRole("button", { name: /Manual setup/ }).getAttribute("aria-expanded")).toBe("true");
  first.unmount();
  mount("/integrations?tab=wiring&connected=gl");
  await screen.findByRole("link", { name: "Open wiring" });
  expect(screen.getByRole("tab", { name: "Bot wiring" }).getAttribute("aria-selected")).toBe("true");
  window.history.replaceState({}, "", "/");
});

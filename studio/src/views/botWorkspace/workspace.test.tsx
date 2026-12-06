// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Router, Route } from "wouter";
import { memoryLocation } from "wouter/memory-location";
import { getBotWorkspace, getWorkspaceConfiguration, type BotWorkspace } from "@/api/botWorkspace";
import { useBotsStore } from "@/store/bots";
import BotWorkspaceView from "./index";
import WorkspaceBoundary from "./WorkspaceBoundary";
import { botWorkspaceHref, withBotWorkspace } from "./context";

const auth = vi.hoisted(() => ({ activeTeamID: "t1", activeTeam: { team_name: "Team one" }, user: { id: "u1" } }));
vi.mock("@/auth/AuthContext", () => ({ useAuth: () => auth }));
vi.mock("@/api/botWorkspace", () => ({ getBotWorkspace: vi.fn(), getWorkspaceConfiguration: vi.fn() }));

const response = (target: string): BotWorkspace => ({ team_id: "t1", bot: "review-pr", target,
  installations: [{ id: "gitlab", connection_id: "c1", repository: "org/same", provider: "gitlab" }, { id: "github", connection_id: "c2", repository: "org/same", provider: "github" }],
  runs: [{ id: `run-${target}`, name: `Review ${target}`, workflow_name: "Review", status: "finished", created_at: "2026-01-01T10:00:00Z" } as BotWorkspace["runs"][number]], has_more: false, history_notice: "Recorded source identity only.",
});

function mount(path: string) {
  const loc = memoryLocation({ path, record: true });
  const tree = () => <Router hook={loc.hook} searchHook={loc.searchHook}><QueryClientProvider client={qc}>
    <Route path="/bots/:name/workspace"><BotWorkspaceView /></Route>
    <Route path="/runs/:id"><WorkspaceBoundary><div>Run console</div></WorkspaceBoundary></Route>
  </QueryClientProvider></Router>;
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return { loc, ...render(tree()), tree };
}
beforeEach(() => {
  vi.clearAllMocks(); auth.activeTeamID = "t1";
  vi.mocked(getWorkspaceConfiguration).mockImplementation(async (team,bot,target,source) => ({team_id:team,bot,target,source,observed_at:"2026-01-01T10:00:00Z",can_manage:false,defaults_visible:false,settings:[],notices:[]}));
  useBotsStore.setState({ bots: [], loading: false, error: null });
  vi.mocked(getBotWorkspace).mockImplementation(async (_t, _b, target) => response(target));
});
afterEach(cleanup);

it("keeps repository + bot through tabs, a run, and its explicit return", async () => {
  const c = { team: "t1", bot: "review-pr", target: "gitlab", tab: "activity" as const };
  const app = mount(botWorkspaceHref(c));
  await screen.findByText("Review gitlab");
  fireEvent.click(screen.getByRole("link", { name: "Runs" }));
  await screen.findByRole("heading", { name: "Related runs" });
  fireEvent.click(screen.getByRole("link", { name: /Review gitlab/ }));
  await screen.findByText("Run console");
  expect(screen.getByRole("link", { name: /Back to review-pr workspace/ }).getAttribute("href")).toContain("target=gitlab&tab=runs");
  fireEvent.click(screen.getByRole("link", { name: /Back to review-pr workspace/ }));
  await screen.findByRole("heading", { name: "Related runs" });
  expect((screen.getByLabelText("Working context") as HTMLSelectElement).value).toBe("gitlab");
  await act(async () => app.loc.navigate(botWorkspaceHref({ ...c, target: "github", tab: "configuration" })));
  expect((await screen.findByRole("link", { name: "Open installation settings →" })).getAttribute("href")).toContain("installation=github");
});

it("never paints a late result from another installation", async () => {
  let release!: (v: BotWorkspace) => void;
  vi.mocked(getBotWorkspace).mockImplementation(async (_t, _b, target) => target === "gitlab" ? new Promise(resolve => { release = resolve; }) : response(target));
  const app = mount(botWorkspaceHref({ team: "t1", bot: "review-pr", target: "gitlab", tab: "runs" }));
  await waitFor(() => expect(release).toBeTypeOf("function"));
  await act(async () => app.loc.navigate(botWorkspaceHref({ team: "t1", bot: "review-pr", target: "github", tab: "runs" })));
  await screen.findByText("Review github");
  await act(async () => release(response("gitlab")));
  expect(screen.queryByText("Review gitlab")).toBeNull();
});

it("admits Vigie without a repository and never mounts a satellite after a team switch", async () => {
  vi.mocked(getBotWorkspace).mockResolvedValue({ ...response("none"), bot: "feed-watch", installations: [] });
  const c = { team: "t1", bot: "feed-watch", target: "none", tab: "configuration" as const };
  const app = mount(botWorkspaceHref(c));
  await screen.findByText("No repository installation is attached. A technical repository may still store configuration or state.");
  expect((await screen.findByRole("link", { name: "Open editable configurations →" })).getAttribute("href")).toContain("workspace_target=none");
  auth.activeTeamID = "t2";
  await act(async () => app.loc.navigate(withBotWorkspace("/runs/run-1", c)));
  await screen.findByText("Workspace team changed");
  expect(screen.queryByText("Run console")).toBeNull();
});


it("links ambiguous older Vigie runs to all contexts without losing bot or team", async () => {
  vi.mocked(getBotWorkspace).mockImplementation(async (_t, _b, target) => ({ ...response(target), bot: "feed-watch", runs: target === "none" ? [] : response(target).runs }));
  mount(botWorkspaceHref({ team: "t1", bot: "feed-watch", target: "none", tab: "runs" }));
  await screen.findByText("No attributed runs yet");
  fireEvent.click(screen.getByRole("link", { name: "View all contexts →" }));
  await screen.findByText("Review all");
  expect(getBotWorkspace).toHaveBeenLastCalledWith("t1", "feed-watch", "all", 20);
});

it("refuses an unknown launch source before loading and requires explicit recovery", async () => {
 mount(botWorkspaceHref({team:"t1",bot:"review-pr",target:"gitlab",tab:"configuration",source:"schedule"}));
 await screen.findByText("Unsupported launch context");
 expect(getWorkspaceConfiguration).not.toHaveBeenCalled();
 fireEvent.click(screen.getByRole("link", {name:"Open webhook defaults explicitly →"}));
 await screen.findByText("Repository configuration");
 expect(getWorkspaceConfiguration).toHaveBeenLastCalledWith("t1", "review-pr", "gitlab", "webhook");
});

it("keeps issue configuration when an older webhook observation arrives late", async () => {
 let release!: (v: Awaited<ReturnType<typeof getWorkspaceConfiguration>>) => void;
 const base = {team_id:"t1", bot:"review-pr", target:"gitlab", observed_at:"2026-01-01T10:00:00Z", can_manage:false, defaults_visible:false, notices:[]};
 vi.mocked(getWorkspaceConfiguration).mockImplementation(async (_team, _bot, _target, source) => source === "webhook"
  ? new Promise(resolve => { release = resolve; })
  : {...base, source, settings:[{name:"issue-setting", override:"paired", source:"issue declaration"}]});
 mount(botWorkspaceHref({team:"t1", bot:"review-pr", target:"gitlab", tab:"configuration"}));
 await waitFor(() => expect(release).toBeTypeOf("function"));
 fireEvent.change(screen.getByLabelText("Launch context"), {target:{value:"issue"}});
 await screen.findByText("issue-setting");
 await act(async () => release({...base, source:"webhook", settings:[{name:"webhook-only", value:"old", source:"installation override"}]}));
 expect(screen.queryByText("webhook-only")).toBeNull();
 expect(screen.getByRole("link", {name:"Open team model providers →"}).getAttribute("href")).toContain("workspace_source=issue");
});

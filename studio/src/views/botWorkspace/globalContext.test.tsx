// @vitest-environment jsdom
import { act, cleanup, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";
import RepoSwitcher from "@/components/shared/RepoSwitcher";
import { botWorkspaceHref, withBotWorkspace } from "./context";

vi.mock("@/hooks/useActiveRepo", () => ({ useActiveRepo: () => ({
  activeRepo: null, overview: true, repos: [], enabled: true, choose: vi.fn(),
}) }));
afterEach(cleanup);

it("keeps one context selector through the workspace and satellites, restoring the global selector outside", async () => {
  const c = { team: "t1", bot: "feed-watch", target: "none", tab: "configuration" as const };
  const loc = memoryLocation({ path: "/bots" });
  render(<Router hook={loc.hook} searchHook={loc.searchHook}><RepoSwitcher /></Router>);
  expect(screen.getByRole("button", { name: /Connect a repo/ })).toBeTruthy();
  for (const path of [botWorkspaceHref(c), ...["/runs/r1", "/bots/feed-watch", "/repos/c1%3A%3Aorg%2Frepo", "/config-editor", "/config-editor/", "/CONFIG-EDITOR"].map(p => withBotWorkspace(p, c))]) {
    await act(async () => loc.navigate(path));
    expect(screen.queryByRole("button", { name: /Connect a repo/ })).toBeNull();
  }
  for (const path of ["/config-editor", "/runs/r1", withBotWorkspace("/integrations", c), withBotWorkspace("/bots/new", c)]) {
    await act(async () => loc.navigate(path));
    expect(screen.getByRole("button", { name: /Connect a repo/ })).toBeTruthy();
  }
});

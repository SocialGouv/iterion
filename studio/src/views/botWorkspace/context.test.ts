import { expect, it } from "vitest";
import { botWorkspaceHref, withBotWorkspace, workspaceFromSearch } from "./context";

it("keeps exact team, bot and installation through a satellite URL", () => {
  const c = { team: "team-1", bot: "review-pr", target: "installation-gitlab", tab: "runs" as const };
  const url = withBotWorkspace("/runs/run-1?node=review", c);
  expect(new URLSearchParams(url.split("?")[1]).get("node")).toBe("review");
  expect(workspaceFromSearch(url.split("?")[1]!)).toEqual(c);
  expect(botWorkspaceHref(c)).toBe("/bots/review-pr/workspace?team=team-1&target=installation-gitlab&tab=runs");
});

it("distinguishes all contexts from an explicit no-repository context", () => {
  for (const target of ["all", "none"]) {
    const c = { team: "team", bot: "feed-watch", target, tab: "configuration" as const };
    expect(workspaceFromSearch(withBotWorkspace("/config-editor?bot=feed-watch", c).split("?")[1]!)).toEqual(c);
  }
  expect(workspaceFromSearch("return=https://example.com")).toBeNull();
  expect(workspaceFromSearch("workspace_team=t&workspace_bot=b")).toBeNull();
});

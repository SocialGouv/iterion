// @vitest-environment jsdom
// Onboarding starts from the bot: pick or upload one, finish its setup on
// its page, then a first run. Each step checks off from live state.
import { afterEach, describe, expect, it } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";

import type { BotSetupSummary } from "@/api/botSetup";
import type { RunSummary } from "@/api/runs";

import GettingStartedCard from "./GettingStartedCard";

afterEach(cleanup);

const summary = (bots: BotSetupSummary["bots"]): BotSetupSummary => ({
  team_id: "t1",
  observed_at: "",
  bots,
});
const run = { id: "r1" } as RunSummary;

describe("GettingStartedCard — bot first", () => {
  it("starts on picking a bot when the team wired none", () => {
    render(<GettingStartedCard repos={[]} runs={[]} summary={summary({})} />);
    const link = screen.getByRole("link", { name: /Pick or upload a bot/ });
    expect(link.getAttribute("href")).toBe("/bots");
  });

  it("sends the next step to the page of the bot that still needs its setup", () => {
    render(
      <GettingStartedCard
        repos={[]}
        runs={[]}
        summary={summary({
          "triage-bot": { overall: "missing", attention_count: 2, configured: true, partial: [] },
        })}
      />,
    );
    expect(screen.queryByRole("link", { name: /Pick or upload a bot/ })).toBeNull();
    expect(screen.getByRole("link", { name: /Finish its setup/ }).getAttribute("href")).toBe(
      "/bots/triage-bot#setup",
    );
  });

  it("asks for the first run once a bot is set up", () => {
    render(
      <GettingStartedCard
        repos={[]}
        runs={[]}
        summary={summary({
          "triage-bot": { overall: "ok", attention_count: 0, configured: true, partial: [] },
        })}
      />,
    );
    expect(screen.getByRole("link", { name: /First run/ }).getAttribute("href")).toBe(
      "/bots/triage-bot",
    );
  });

  it("disappears once every step is done", () => {
    const { container } = render(
      <GettingStartedCard
        repos={[]}
        runs={[run]}
        summary={summary({
          "triage-bot": { overall: "ok", attention_count: 0, configured: true, partial: [] },
        })}
      />,
    );
    expect(container.firstChild).toBeNull();
  });
});

import { describe, expect, it, vi } from "vitest";

vi.mock("./client", () => ({ request: vi.fn() }));

import { QueryClient } from "@tanstack/react-query";

import {
  type BotSetup,
  type BotSetupSummary,
  botSetupKey,
  botSetupSummaryKey,
  getBotSetup,
  getBotSetupSummary,
  invalidateBotSetup,
  setupChipFor,
  stepSettled,
} from "./botSetup";
import { request } from "./client";

const requestMock = vi.mocked(request);

const summary: BotSetupSummary = {
  team_id: "t1",
  observed_at: "",
  bots: {
    ready: { overall: "ok", attention_count: 0, configured: true, partial: [] },
    na: { overall: "n/a", attention_count: 0, configured: true, partial: [] },
    worried: { overall: "unknown", attention_count: 3, configured: true, partial: [] },
    bare: { overall: "missing", attention_count: 5, configured: false, partial: [] },
  },
};

describe("setupChipFor — the list chip of a bot (contract table)", () => {
  it("reads Ready, Needs attention (n) and Not set up off the summary", () => {
    expect(setupChipFor(summary, "ready", true)).toEqual({ kind: "ready" });
    expect(setupChipFor(summary, "na", false)).toEqual({ kind: "ready" });
    expect(setupChipFor(summary, "worried", false)).toEqual({ kind: "attention", count: 3 });
    expect(setupChipFor(summary, "bare", true)).toEqual({ kind: "not-set-up" });
  });

  it("gives an unwired catalog bot no chip", () => {
    expect(setupChipFor(summary, "bare", false)).toBeNull();
  });

  it("gives no chip without a summary, or for a bot it does not describe", () => {
    expect(setupChipFor(null, "ready", true)).toBeNull();
    expect(setupChipFor(undefined, "ready", true)).toBeNull();
    expect(setupChipFor(summary, "unknown-bot", true)).toBeNull();
  });
});

describe("the setup clients", () => {
  it("reads the bot's setup under the team in the path, its lists made whole", async () => {
    requestMock.mockResolvedValueOnce({
      bot: "a b",
      overall: "n/a",
      origin: "tenant",
      source: { state: "ok", summary: "" },
      repositories: { state: "n/a", summary: "", repos: null },
      triggers: { state: "n/a", summary: "", declared: null, subscriptions: null, schedules: null, webhooks: null },
      secrets: { state: "n/a", summary: "", required: null, bound: null, unbound: null, dangling: null },
      funding: { state: "ok", summary: "", warnings: null },
      first_run: { state: "missing", summary: "", window_days: 30 },
    } as unknown as BotSetup);
    const s = await getBotSetup("t 1", "a b");
    expect(requestMock).toHaveBeenCalledWith("/teams/t%201/bots/a%20b/setup");
    expect(s.repositories.repos).toEqual([]);
    expect(s.triggers.webhooks).toEqual([]);
    expect(s.secrets.unbound).toEqual([]);
    expect(s.funding.warnings).toEqual([]);
  });

  it("narrows a state this studio does not know to unknown, never to a settled one", async () => {
    requestMock.mockResolvedValueOnce({
      bot: "b",
      overall: "fine",
      origin: "elsewhere",
      source: { state: "fine", summary: "" },
      repositories: { state: "ok", summary: "", repos: [] },
      triggers: { state: "ok", summary: "", declared: [], subscriptions: [], schedules: [], webhooks: [] },
      secrets: { state: "ok", summary: "", required: [], bound: [], unbound: [], dangling: [] },
      funding: { state: "ok", summary: "", warnings: [] },
      first_run: { state: "ok", summary: "", window_days: 30 },
    } as unknown as BotSetup);
    const s = await getBotSetup("t1", "b");
    expect(s.overall).toBe("unknown");
    expect(s.source.state).toBe("unknown");
    expect(s.origin).toBe("catalog");
    expect(s.repositories.state).toBe("ok");
  });

  it("reads the team's summary", async () => {
    requestMock.mockResolvedValueOnce({ team_id: "t1", observed_at: "", bots: null });
    const s = await getBotSetupSummary("t1");
    expect(requestMock).toHaveBeenCalledWith("/teams/t1/bots/setup-summary");
    expect(s.bots).toEqual({});
  });

  it("invalidates the bot's view and the list summary after a mutation", () => {
    const qc = new QueryClient();
    const spy = vi.spyOn(qc, "invalidateQueries");
    invalidateBotSetup(qc, "t1", "revi");
    expect(spy).toHaveBeenCalledWith({ queryKey: botSetupKey("t1", "revi") });
    expect(spy).toHaveBeenCalledWith({ queryKey: botSetupSummaryKey("t1") });
  });

  it("counts ok and n/a as settled, and nothing else", () => {
    expect(stepSettled("ok")).toBe(true);
    expect(stepSettled("n/a")).toBe(true);
    expect(stepSettled("attention")).toBe(false);
    expect(stepSettled("unknown")).toBe(false);
    expect(stepSettled("missing")).toBe(false);
  });
});

// @vitest-environment jsdom
// The Triggers step: a keepalive schedule reads as its interval, never as an
// empty cron to edit; a disabled schedule or subscription is listed but does
// not wire its kind.
import { afterEach, describe, expect, it } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";

import { setupWith } from "../../__fixtures__/botSetup";
import TriggersStep from "./TriggersStep";

function mount(triggers: Partial<ReturnType<typeof setupWith>["triggers"]>) {
  const setup = setupWith({ triggers: "ok" });
  setup.repositories = { ...setup.repositories, repos: [] };
  setup.triggers = { ...setup.triggers, ...triggers };
  render(
    <QueryClientProvider client={new QueryClient()}>
      <TriggersStep setup={setup} teamID="t1" botName="triage-bot" addHref="/bots/triage-bot?add=1" />
    </QueryClientProvider>,
  );
}

afterEach(cleanup);

describe("TriggersStep", () => {
  it("shows a keepalive schedule's interval, read-only", () => {
    mount({
      declared: ["keepalive"],
      schedules: [{ id: "k1", cron: "", interval_seconds: 30, timezone: "UTC", enabled: true }],
    });
    screen.getByText("every 30 s (keepalive)");
    screen.getByText("Relaunches every 30 s");
    expect(screen.queryByLabelText(/Cron for the schedule/)).toBeNull();
  });

  it("keeps the cron editor for a cron schedule", () => {
    mount({
      declared: ["schedule"],
      schedules: [{ id: "c1", cron: "0 5 * * 1", timezone: "UTC", enabled: true }],
    });
    expect((screen.getByLabelText("Cron for the schedule c1") as HTMLInputElement).value).toBe("0 5 * * 1");
    expect(screen.queryByText("Add to repo")).toBeNull();
  });

  it("does not count a disabled schedule as wiring the schedule kind", () => {
    mount({
      declared: ["schedule"],
      schedules: [{ id: "c1", cron: "0 5 * * 1", timezone: "UTC", enabled: false }],
    });
    screen.getByText("Add to repo");
  });

  it("does not count a disabled subscription as wiring its kind", () => {
    mount({
      declared: ["board"],
      subscriptions: [{ id: "sub1", kind: "board", enabled: false }],
    });
    screen.getByText("Set up in Automations");
  });
});

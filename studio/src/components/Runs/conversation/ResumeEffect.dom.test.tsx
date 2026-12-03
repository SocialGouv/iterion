// @vitest-environment jsdom
import { afterEach, expect, it } from "vitest";
import { cleanup, render } from "@testing-library/react";
import type { RunHeader, RunSnapshot } from "@/api/runs";
import { runStore } from "@/store/run";
import { ResumeEffect } from "./HumanPromptForm";

afterEach(() => { cleanup(); runStore.getState().reset(); });

function paused(warm_hold?: RunHeader["warm_hold"]) {
  runStore.getState().applySnapshot({ run: { id: "r", status: "paused_waiting_human", warm_hold } as RunHeader, executions: [], last_seq: 1 } as RunSnapshot);
}

// ADR-184 point 4: the pause form says what submitting does — a run held
// warm continues in place; any other resumes in a new sandbox.
it("says a run held warm continues in place", () => {
  paused({ since: "2026-12-03T18:00:00Z", until: "2026-12-03T18:15:00Z", node_id: "approval", pause_seq: 3 });
  const { getByTestId } = render(<ResumeEffect />);
  expect(getByTestId("resume-effect").textContent).toContain("continues the run in place");
});

it("says a parked run resumes in a new sandbox", () => {
  paused();
  const { getByTestId } = render(<ResumeEffect />);
  expect(getByTestId("resume-effect").textContent).toContain("new sandbox");
});

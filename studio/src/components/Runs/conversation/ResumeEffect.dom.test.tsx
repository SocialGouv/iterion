// @vitest-environment jsdom
import { afterEach, expect, it } from "vitest";
import { act, cleanup, render } from "@testing-library/react";
import type { RunEvent, RunHeader, RunSnapshot } from "@/api/runs";
import { runStore } from "@/store/run";
import { ResumeEffect } from "./HumanPromptForm";

afterEach(() => { cleanup(); runStore.getState().reset(); });

const soon = () => new Date(Date.now() + 15 * 60_000).toISOString();
function paused(warm_hold?: RunHeader["warm_hold"], id = "r") {
  runStore.getState().setRunId(id);
  runStore.getState().applySnapshot({ run: { id, status: "paused_waiting_human", warm_hold } as RunHeader, executions: [], last_seq: 1 } as RunSnapshot);
}
const copy = (c: HTMLElement) => c.querySelector('[data-testid="resume-effect"]')?.textContent ?? "";
const event = (seq: number, type: string, data: Record<string, unknown> = {}) =>
  ({ run_id: "r", seq, timestamp: new Date().toISOString(), type, data }) as unknown as RunEvent;

// ADR-184 point 4: the pause form says what submitting does, and the copy
// follows the window — a run held warm continues in place; any other resumes
// in a new sandbox.
it("says a run held warm continues in place", () => {
  paused({ since: new Date().toISOString(), until: soon(), node_id: "approval", pause_seq: 3 });
  const { container } = render(<ResumeEffect runId="r" />);
  expect(copy(container)).toContain("continues the run in place");
});

it("says a parked run resumes in a new sandbox", () => {
  paused();
  const { container } = render(<ResumeEffect runId="r" />);
  expect(copy(container)).toContain("new sandbox");
});

it("follows the stream: held live, then released", () => {
  paused();
  const { container } = render(<ResumeEffect runId="r" />);
  act(() => runStore.getState().applyEventsBatch([event(2, "run_warm_held", { node_id: "approval", until: soon() })]));
  expect(copy(container)).toContain("continues the run in place");
  act(() => runStore.getState().applyEventsBatch([event(3, "run_warm_released", { outcome: "expired" })]));
  expect(copy(container)).toContain("new sandbox");
});

it("never reads an ended window or another run's hold", () => {
  paused({ since: new Date().toISOString(), until: new Date(Date.now() - 60_000).toISOString(), node_id: "approval", pause_seq: 3 });
  const ended = render(<ResumeEffect runId="r" />);
  expect(copy(ended.container)).toContain("new sandbox");
  cleanup();
  paused({ since: new Date().toISOString(), until: soon(), node_id: "approval", pause_seq: 3 }, "x");
  const other = render(<ResumeEffect runId="y" />);
  expect(copy(other.container)).toContain("new sandbox");
});

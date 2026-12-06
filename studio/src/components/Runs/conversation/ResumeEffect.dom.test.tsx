// @vitest-environment jsdom
import { afterEach, expect, it } from "vitest";
import { act, cleanup, render } from "@testing-library/react";
import type { RunEvent, RunHeader, RunSnapshot } from "@/api/runs";
import { runStore } from "@/store/run";
import { useServerInfoStore } from "@/store/serverInfo";
import { ResumeEffect } from "./HumanPromptForm";

afterEach(() => { cleanup(); runStore.getState().reset(); useServerInfoStore.setState({ info: null }); });

const soon = () => new Date(Date.now() + 15 * 60_000).toISOString();
const CLOUD = { mode: "cloud" } as never;
const LOCAL = { mode: "local" } as never;
function paused(warm_hold?: RunHeader["warm_hold"], id = "r") {
  runStore.getState().setRunId(id);
  runStore.getState().applySnapshot({ run: { id, status: "paused_waiting_human", warm_hold } as RunHeader, executions: [], last_seq: 1 } as RunSnapshot);
}
const copy = (c: HTMLElement) => c.querySelector('[data-testid="resume-effect"]')?.textContent ?? "";
const event = (seq: number, type: string, data: Record<string, unknown> = {}) =>
  ({ run_id: "r", seq, timestamp: new Date().toISOString(), type, data }) as unknown as RunEvent;

// ADR-184 point 4: the pause form says what submitting does, and the copy
// follows the window and the run's mode — a run held warm continues in
// place; a parked cloud run resumes in a new sandbox; a local run has no
// sandbox and resumes at once (Revi's note: it used to promise a sandbox
// restart that never happens locally).
it("says a run held warm continues in place", () => {
  useServerInfoStore.setState({ info: CLOUD });
  paused({ since: new Date().toISOString(), until: soon(), node_id: "approval", pause_seq: 3 });
  const { container } = render(<ResumeEffect runId="r" />);
  expect(copy(container)).toContain("continues the run in place");
});

it("says a parked cloud run resumes in a new sandbox", () => {
  useServerInfoStore.setState({ info: CLOUD });
  paused();
  const { container } = render(<ResumeEffect runId="r" />);
  expect(copy(container)).toContain("new sandbox");
  expect(copy(container)).toContain("about a minute");
});

// Mutation: one copy for every mode, and a local run is promised a sandbox.
it("never promises a local run a sandbox", () => {
  useServerInfoStore.setState({ info: LOCAL });
  paused();
  const { container } = render(<ResumeEffect runId="r" />);
  expect(copy(container)).toContain("at once");
  expect(copy(container)).not.toMatch(/sandbox|minute/);
});

it("follows the stream: held live, then released", () => {
  useServerInfoStore.setState({ info: CLOUD });
  paused();
  const { container } = render(<ResumeEffect runId="r" />);
  act(() => runStore.getState().applyEventsBatch([event(2, "run_warm_held", { node_id: "approval", until: soon() })]));
  expect(copy(container)).toContain("continues the run in place");
  act(() => runStore.getState().applyEventsBatch([event(3, "run_warm_released", { outcome: "expired" })]));
  expect(copy(container)).toContain("new sandbox");
});

it("never reads an ended window or another run's hold", () => {
  useServerInfoStore.setState({ info: CLOUD });
  paused({ since: new Date().toISOString(), until: new Date(Date.now() - 60_000).toISOString(), node_id: "approval", pause_seq: 3 });
  const ended = render(<ResumeEffect runId="r" />);
  expect(copy(ended.container)).toContain("new sandbox");
  cleanup();
  paused({ since: new Date().toISOString(), until: soon(), node_id: "approval", pause_seq: 3 }, "x");
  const other = render(<ResumeEffect runId="y" />);
  expect(copy(other.container)).toContain("new sandbox");
});

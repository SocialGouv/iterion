// @vitest-environment jsdom
import { afterEach, expect, it } from "vitest";
import { createElement } from "react";
import { act, cleanup, render, renderHook } from "@testing-library/react";
import { useInlineSubbotData } from "@/hooks/useInlineSubbotData";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { RunAttempt, RunEvent, RunHeader, RunSnapshot } from "@/api/runs";
import { runStore } from "@/store/run";
import { BudgetSection } from "@/components/Runs/leftPanel/overview/BudgetSection";
import { useRunMetrics } from "@/hooks/useRunMetrics";
import { useNodeLabel } from "./runChat/useNodeLabel";
import { useSelectionState } from "@/components/Runs/runView/useSelectionState";

const iso = (ms: number) => new Date(Date.UTC(2026, 0, 1) + ms).toISOString();
const a: RunAttempt = { id: "a", started_at: iso(0), workflow_hash: "old" };
const b: RunAttempt = { id: "b", started_at: iso(100000), workflow_hash: "new" };
function snapshot(attempts: RunAttempt[]) {
  return { run: { id: "r", status: "failed_resumable", attempts, active_duration_ms: 20000 } as RunHeader, executions: [], last_seq: 3 } as RunSnapshot;
}
afterEach(() => { cleanup(); runStore.getState().reset(); });

// Mutation: keep the old header anchor/base after the live resume event.
it("advances duration from the resume clock before the next snapshot", () => {
  runStore.getState().applySnapshot(snapshot([a]));
  runStore.getState().applyEventsBatch([
    { run_id: "r", seq: 4, type: "run_resumed", timestamp: iso(100000), active_ms: 20000, data: { attempt: b } },
    { run_id: "r", seq: 5, type: "node_started", timestamp: iso(100010), active_ms: 20010, node_id: "work", data: { iteration: 0 } },
  ] as RunEvent[]);
  runStore.getState().setSelectedAttemptID("b");
  const { result } = renderHook(() => useRunMetrics(Date.parse(iso(105000))));
  expect(result.current.durationMs).toBe(5000);
});

// Mutation: remove attemptKey from the selection reset effect. A historical
// scrub then clips every execution on return to the current attempt.
it("clears scrub and node picks when switching attempts", () => {
  const { result, rerender } = renderHook(({ key }) => useSelectionState("r", key), { initialProps: { key: "a" } });
  act(() => { result.current.setScrubSeq(1); result.current.handleSelectNode("old"); });
  rerender({ key: "b" });
  expect(result.current.scrubSeq).toBeNull();
  expect(result.current.manualSelectedNodeId).toBeNull();
});

// Mutation: omit the attempt key in useNodeLabel's workflow query.
it("uses the selected attempt's authored labels", () => {
  runStore.getState().setRunId("r");
  runStore.getState().applySnapshot(snapshot([a, b]));
  runStore.getState().setSelectedAttemptID("a");
  const client = new QueryClient();
  client.setQueryData(["run-workflow", "r"], { nodes: [{ id: "work", description: "Changed" }] });
  client.setQueryData(["run-workflow", "r", "a"], { nodes: [{ id: "work", description: "Original" }] });
  const { result } = renderHook(() => useNodeLabel(), { wrapper: ({ children }) => createElement(QueryClientProvider, { client }, children) });
  expect(result.current("work")).toBe("Original");
});

// Mutation: extrapolate an absent monotonic clock from the last tool event.
it("counts from resume when the stream has no active_ms clock", () => {
  runStore.getState().applySnapshot(snapshot([a]));
  runStore.getState().applyEventsBatch([
    { run_id: "r", seq: 4, type: "run_resumed", timestamp: iso(100000), data: { attempt: b } },
    { run_id: "r", seq: 5, type: "tool_called", timestamp: iso(103000), node_id: "work", data: {} },
  ] as RunEvent[]);
  runStore.getState().setSelectedAttemptID("b");
  const { result } = renderHook(() => useRunMetrics(Date.parse(iso(105000))));
  expect(result.current.durationMs).toBe(5000);
});

// Mutation: use metrics.durationMs directly as the cumulative budget meter.
it("keeps cumulative duration spend in the current attempt budget meter", () => {
  const snap = snapshot([a, b]);
  snap.run.status = "finished";
  snap.run.budget = { max_duration: "60s" };
  snap.run.checkpoint = { budget_elapsed_ns: 55000000000 } as NonNullable<RunHeader["checkpoint"]>;
  runStore.getState().applySnapshot(snap);
  const metrics = { costUsd: 0, totalTokens: 0, durationMs: 5000 } as import("@/hooks/useRunMetrics").RunMetrics;
  const { container } = render(<BudgetSection run={snap.run} metrics={metrics} />);
  expect(container.textContent).toContain("55s");
  // ADR-184 point 5: the budget says its scope.
  expect(container.querySelector('[data-testid="budget-scope"]')?.textContent).toContain("whole run");
});

// Mutation: ignore historical in useInlineSubbotData. The cached current
// child graph then changes an older parent attempt's graph.
it("keeps historical child graphs compact instead of inlining current source", () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  client.setQueryData(["run-workflow", "child"], { nodes: [{ id: "new_node" }], edges: [], name: "new" });
  const children = new Map([["sub", [{ id: "child", status: "finished" } as import("@/api/runs").RunSummary]]]);
  const { result } = renderHook(() => useInlineSubbotData(children, new Map(), true), { wrapper: ({ children }) => createElement(QueryClientProvider, { client }, children) });
  expect(result.current.childWorkflowsByNode.size).toBe(0);
  expect(result.current.childExecutionsByRun.size).toBe(0);
});

// ADR-184: the run view opens on the whole run — its duration totals every
// attempt, from the engine's cumulative active clock. Mutation: fall back to
// the header base alone, and the resumed attempt's progress is lost.
it("totals the whole run's duration across attempts by default", () => {
  runStore.getState().applySnapshot(snapshot([a]));
  runStore.getState().applyEventsBatch([
    { run_id: "r", seq: 4, type: "run_resumed", timestamp: iso(100000), active_ms: 20000, data: { attempt: b } },
    { run_id: "r", seq: 5, type: "node_started", timestamp: iso(100010), active_ms: 20010, node_id: "work", data: { iteration: 0 } },
  ] as RunEvent[]);
  const { result } = renderHook(() => useRunMetrics(Date.parse(iso(105000))));
  expect(result.current.durationMs).toBe(25000);
});

// A header anchor older than the last pause would count the pause as active
// time: the whole view then follows the engine's clock alone.
it("never counts a pause through a stale header anchor", () => {
  const snap = snapshot([a]);
  snap.run.status = "running";
  snap.run.active_duration_ms = 0;
  snap.run.current_run_start = iso(0);
  runStore.getState().applySnapshot(snap);
  runStore.getState().applyEventsBatch([
    { run_id: "r", seq: 4, type: "run_paused", timestamp: iso(10000), active_ms: 10000, node_id: "gate", data: {} },
    { run_id: "r", seq: 5, type: "run_resumed", timestamp: iso(3600000), active_ms: 10000, data: { attempt: b } },
    { run_id: "r", seq: 6, type: "node_started", timestamp: iso(3601000), active_ms: 11000, node_id: "work", data: { iteration: 0 } },
  ] as RunEvent[]);
  const { result } = renderHook(() => useRunMetrics(Date.parse(iso(3610000))));
  expect(result.current.durationMs).toBeLessThan(60000);
});

// ADR-184 point 2: the run view's cost and tokens total every attempt by
// default; one attempt selected, they are that attempt's. Mutation: total
// the latest attempt's events only, and the whole run reads cost 2.
it("totals cost and tokens over every attempt by default", async () => {
  const first = { id: "a", started_at: iso(0) } as RunAttempt;
  const second = { id: "b", started_at: iso(100000) } as RunAttempt;
  const meter = (seq: number, type: string, node_id: string, data: Record<string, unknown>, at: number) =>
    ({ run_id: "r", seq, type, node_id, timestamp: iso(at), data }) as RunEvent;
  runStore.getState().applySnapshot(snapshot([first]));
  runStore.getState().applyEventsBatch([
    meter(4, "node_finished", "work", { output: { _tokens: 10, _cost_usd: 1 } }, 1000),
    meter(5, "run_resumed", "", { attempt: second, cause: { kind: "resumed_after_failure" } }, 100000),
    meter(6, "node_finished", "work", { output: { _tokens: 20, _cost_usd: 2 } }, 101000),
  ] as RunEvent[]);
  const whole = renderHook(() => useRunMetrics(Date.parse(iso(105000))));
  expect(whole.result.current.costUsd).toBe(3);
  expect(whole.result.current.totalTokens).toBe(30);
  whole.unmount();
  runStore.getState().setSelectedAttemptID("a");
  const one = renderHook(() => useRunMetrics(Date.parse(iso(105000))));
  expect(one.result.current.costUsd).toBe(1);
  expect(one.result.current.totalTokens).toBe(10);
});

// A run paused at its budget cap, had the cap raised and resumed: the whole-run
// view must not keep the earlier attempt's "exceeded" on screen. The budget's
// state is the latest attempt's; only the totals span every attempt (ADR-184).
// Found by Revi (R47dabc). Mutation: read the budget state from every attempt.
it("keeps an earlier attempt's budget_exceeded out of the whole-run budget state", async () => {
  const first = { id: "a", started_at: iso(0) } as RunAttempt;
  const second = { id: "b", started_at: iso(100000) } as RunAttempt;
  const meter = (seq: number, type: string, node_id: string, data: Record<string, unknown>, at: number) =>
    ({ run_id: "r", seq, type, node_id, timestamp: iso(at), data }) as RunEvent;
  runStore.getState().applySnapshot(snapshot([first]));
  runStore.getState().applyEventsBatch([
    meter(4, "budget_warning", "", { dimension: "cost", used: 9, limit: 10 }, 900),
    meter(5, "budget_exceeded", "", { dimension: "cost", used: 11, limit: 10 }, 1000),
    meter(6, "run_resumed", "", { attempt: second, cause: { kind: "operator_resume" } }, 100000),
    meter(7, "node_finished", "work", { output: { _cost_usd: 1, _tokens: 5 } }, 101000),
  ] as RunEvent[]);
  const read = () => renderHook(() => useRunMetrics(Date.parse(iso(105000)))).result.current;
  // Whole run: the earlier attempt's exceeded cap and warning are off, and the
  // cost totals every attempt.
  const whole = read();
  expect(whole.budgetExceeded).toBe(false);
  expect(whole.budgetWarning).toBeNull();
  expect(whole.costUsd).toBe(1);
  // The earlier attempt, selected, still shows what it hit.
  runStore.getState().setSelectedAttemptID("a");
  const one = read();
  expect(one.budgetExceeded).toBe(true);
  expect(one.budgetWarning).toMatchObject({ dimension: "cost" });
});

// A resumed run worked 20 s before its resume and 5 s since. In the whole-run
// view the budget's duration meter reads 25 s: useRunMetrics already totals
// every attempt, so the latest attempt's opening clock must not be added on
// top. Found by Revi (R3a2884), and listed here as a low "partial history
// only" before that — it is every resumed run. Mutation: add the opening
// clock in the whole-run scope, and the meter reads 45 s.
it("counts a resumed run's budget duration once in the whole-run view", () => {
  const first = { id: "a", started_at: iso(0) } as RunAttempt;
  const second = { id: "b", started_at: iso(100000) } as RunAttempt;
  const snap = snapshot([first, second]);
  snap.run.status = "running";
  snap.run.budget = { max_duration: "60s" };
  runStore.getState().applySnapshot(snap);
  runStore.getState().applyEventsBatch([
    { run_id: "r", seq: 4, type: "run_resumed", timestamp: iso(100000), active_ms: 20000, data: { attempt: second } },
  ] as RunEvent[]);
  const metrics = { costUsd: 0, totalTokens: 0, durationMs: 25000 } as import("@/hooks/useRunMetrics").RunMetrics;
  const { container } = render(<BudgetSection run={snap.run} metrics={metrics} />);
  expect(container.textContent).toContain("25s");
  expect(container.textContent).not.toContain("45s");
});

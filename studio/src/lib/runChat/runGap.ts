import type { AttemptCause } from "@/api/runs/types";

// The words of a pause and a resume on the timeline (ADR-184). The cause is
// the producer's, carried on run_resumed: nothing here rebuilds it.

export function pausedText(nodeId: string, reason: unknown): string {
  switch (reason) {
    case "operator":
      return "⏸ Paused by an operator";
    case "cost_cap_daily":
      return "⏸ Paused: the daily spend cap was reached";
    case "budget_cap_run":
      return "⏸ Paused: the run's budget was reached";
  }
  return nodeId ? `⏸ Waiting for your answer on ${nodeId}: sandbox saved` : "⏸ Paused";
}

export function heldText(nodeId: string, until: unknown): string {
  const at = typeof until === "string" ? new Date(until).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }) : "";
  return `⏸ Waiting for your answer on ${nodeId}: sandbox kept warm${at ? ` until ${at}` : ""}`;
}

export function resumedText(cause: AttemptCause | undefined): string {
  if (cause?.warm) return "▶ Continued in place";
  switch (cause?.kind) {
    case "resumed_after_answer":
      return "▶ Resumed after your answer: new sandbox";
    case "resumed_after_failure":
      return "▶ Resumed after a failure: new sandbox";
    case "operator_resume":
      return "▶ Resumed by an operator: new sandbox";
    case "capacity_retry":
      return "▶ Retried once capacity came back: new sandbox";
    case "recovered":
      return "▶ Recovered after a lost runner: new sandbox";
  }
  return "▶ Resumed";
}

// The restart a cold resume paid: from its run_resumed to the first node
// that started again, in whole seconds.
export function restartSuffix(resumedAt: string, startedAt: string): string {
  const ms = Date.parse(startedAt) - Date.parse(resumedAt);
  return Number.isFinite(ms) && ms >= 0 ? ` (${Math.round(ms / 1000)} s)` : "";
}

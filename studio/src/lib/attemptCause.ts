import type { RunAttempt } from "@/api/runs";

// Why an attempt was opened, in words (ADR-184): written by the producer that
// opened it, never rebuilt from the event stream.
export function attemptCauseText(attempt: RunAttempt): string | null {
  const cause = attempt.cause;
  if (!cause) return null;
  switch (cause.kind) {
    case "started":
      return "started";
    case "resumed_after_answer":
      return cause.node_id ? `resumed after your answer on ${cause.node_id}` : "resumed after your answer";
    case "resumed_after_failure":
      return "resumed after a failure";
    case "operator_resume":
      return "resumed by an operator";
    case "capacity_retry":
      return "retried once capacity came back";
    case "recovered":
      return "recovered after a lost runner";
    default:
      return cause.kind;
  }
}

// An attempt's label in the picker: "2 · resumed after your answer on
// approval, 18:40"; an attempt recorded before causes keeps its hash.
export function attemptLabel(attempt: RunAttempt, index: number): string {
  const at = new Date(attempt.started_at).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
  const why = attemptCauseText(attempt);
  return why ? `${index + 1} · ${why}, ${at}` : `${index + 1} · ${at} · ${attempt.workflow_hash?.slice(0, 8) ?? ""}`;
}

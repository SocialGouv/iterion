import { describe, expect, it } from "vitest";
import type { RunAttempt } from "@/api/runs";
import { attemptCauseText, attemptLabel } from "./attemptCause";

const at = "2026-12-03T18:40:00Z";
const attempt = (cause?: RunAttempt["cause"]): RunAttempt => ({ id: "x", started_at: at, workflow_hash: "abcdef0123", cause });

// ADR-184: an attempt is labelled by why it was opened, in the producer's
// cause — never one rebuilt from the stream.
describe("attempt cause labels", () => {
  it("names each cause", () => {
    expect(attemptCauseText(attempt({ kind: "started" }))).toBe("started");
    expect(attemptCauseText(attempt({ kind: "resumed_after_answer", node_id: "approval" }))).toBe("resumed after your answer on approval");
    expect(attemptCauseText(attempt({ kind: "resumed_after_failure" }))).toBe("resumed after a failure");
    expect(attemptCauseText(attempt({ kind: "operator_resume" }))).toBe("resumed by an operator");
    expect(attemptCauseText(attempt({ kind: "capacity_retry" }))).toBe("retried once capacity came back");
    expect(attemptCauseText(attempt({ kind: "recovered" }))).toBe("recovered after a lost runner");
  });

  it("labels an attempt by its rank and cause, and an older one by its hash", () => {
    expect(attemptLabel(attempt({ kind: "resumed_after_answer", node_id: "approval" }), 1)).toMatch(/^2 · resumed after your answer on approval, /);
    expect(attemptLabel(attempt(), 0)).toMatch(/^1 · .* · abcdef01$/);
  });
});

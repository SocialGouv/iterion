import { Select } from "@/components/ui/Select";
import { useRunAttempt } from "@/hooks/useRunAttempt";
import { attemptLabel } from "@/lib/attemptCause";
import { WHOLE_RUN } from "@/lib/runAttempt";
import { useRunStore } from "@/store/run";

// The attempt filter (ADR-184): the run view shows the whole run by default —
// totals over every attempt — and narrows to one attempt, labelled by why it
// was opened.
export function AttemptPicker() {
  const { attempts, attempt, whole } = useRunAttempt();
  const select = useRunStore((s) => s.setSelectedAttemptID);
  if (!attempt || attempts.length < 2) return null;
  return <label className="flex items-center gap-2 px-3 py-1 text-xs text-fg-muted">
    Attempts
    <Select fit aria-label="Execution attempt" value={whole ? WHOLE_RUN : attempt.id}
      onChange={(e) => select(e.target.value)}>
      <option value={WHOLE_RUN}>All {attempts.length} attempts</option>
      {attempts.map((a, i) => <option key={a.id} value={a.id}>{attemptLabel(a, i)}</option>)}
    </Select>
    <span>{whole ? "Totals for the whole run" : "Metrics for this attempt"}</span>
  </label>;
}

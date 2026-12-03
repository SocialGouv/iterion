import { useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";

import { Button } from "@/components/ui/Button";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Spinner } from "@/components/ui/Spinner";
import { errorMessage } from "@/lib/errorHints";
import { formatDateTime } from "@/lib/format";
import {
  getRunPolicy,
  isWarmWindow,
  putRunPolicy,
  runPolicyPath,
  type RunPolicyLevel,
} from "@/api/runPolicy";

const levelName: Record<RunPolicyLevel["scope"], string> = {
  platform: "platform",
  org: "organization",
  team: "team",
  bot: "bot",
};

// RunPolicySection edits one level of the run policy (ADR-183): how long a
// run paused at a human gate keeps its runner and sandbox before it is
// parked. It shows what the level resolves to and where that comes from,
// and writes this level only, under the updated_at it read.
export default function RunPolicySection({
  level,
  canManage,
}: {
  level: RunPolicyLevel;
  canManage: boolean;
}) {
  const queryClient = useQueryClient();
  const queryKey = ["run-policy", runPolicyPath(level)];
  const query = useQuery({ queryKey, queryFn: () => getRunPolicy(level) });
  const [draft, setDraft] = useState<string | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  if (query.isLoading) return <Spinner />;
  if (query.isError) return <InlineBanner tone="danger">{errorMessage(query.error)}</InlineBanner>;
  const view = query.data ?? null;
  // A backend that predates run policies (404): nothing to edit.
  if (view === null) return null;

  const stored = view.policy?.human_pause_warm ?? "";
  const value = draft ?? stored;
  const source = view.effective.sources?.human_pause_warm ?? "default";

  const write = async (policy: { human_pause_warm: string } | null) => {
    setBusy(true);
    setErr(null);
    try {
      await putRunPolicy(level, {
        policy: policy === null ? null : { ...(view.policy ?? {}), ...policy },
        expected_updated_at: view.updated_at,
      });
      setDraft(null);
      await queryClient.invalidateQueries({ queryKey });
    } catch (e) {
      setErr(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  const save = () => {
    if (!isWarmWindow(value)) {
      setErr(`"${value}" is not a duration: write it as 15m, 90s or 1h30m — 0s parks at once.`);
      return;
    }
    void write({ human_pause_warm: value.trim() });
  };

  return (
    <section
      aria-labelledby="run-policy-heading"
      className="bg-surface-1 border border-border-subtle rounded-[var(--radius-lg)] shadow-[var(--shadow-sm)] p-4 space-y-2"
    >
      <h3 id="run-policy-heading" className="text-sm font-medium">
        Warm window for human-gate pauses
        <span className="ml-2 text-xs font-normal text-fg-muted">{levelName[level.scope]} level · ADR-183</span>
      </h3>
      <p className="text-xs text-fg-muted">
        A run paused at a human gate keeps its runner and sandbox for this long: an answer inside the window continues
        it in place, with no new attempt. Past it, the run is parked and an answer resumes it cold. 0s parks at once.
        The nearest level that sets it wins; a run keeps the window it launched with.
      </p>
      <p className="text-xs" data-testid="run-policy-effective">
        Effective here: <span className="font-mono">{view.effective.human_pause_warm}</span>, from the {source} level.
      </p>
      <div className="flex items-center gap-2">
        <label className="flex items-center gap-2 text-xs text-fg-muted">
          This level
          <input
            className="w-32 font-mono text-xs bg-surface-0 border border-border-control rounded-[var(--radius-md)] px-2 py-1"
            value={value}
            placeholder="inherits"
            disabled={!canManage || busy}
            onChange={(e) => setDraft(e.target.value)}
          />
        </label>
        {canManage && (
          <>
            <Button disabled={busy || value.trim() === "" || value === stored} onClick={save}>
              Save
            </Button>
            <Button variant="ghost" disabled={busy || view.policy === null} onClick={() => void write(null)}>
              Inherit
            </Button>
          </>
        )}
      </div>
      {view.updated_at && (
        <p className="text-xs text-fg-muted">
          {formatDateTime(view.updated_at)}
          {view.updated_by ? ` · ${view.updated_by}` : ""}
        </p>
      )}
      {err && <InlineBanner tone="danger">{err}</InlineBanner>}
    </section>
  );
}

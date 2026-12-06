import { ResumeEffect } from "@/components/Runs/conversation/HumanPromptForm";
import { errorMessage } from "@/lib/errorHints";
import { useEffect, useMemo, useState } from "react";

import { isForceResumeRequiredError, resumeRun } from "@/api/runs";
import { Button, Textarea } from "@/components/ui";
import { useRunCanAct } from "@/hooks/useRunCanAct";
import {
  askUserAllowsFreeText,
  askUserOptions,
  isReservedQuestionKey,
  permissionMarker,
} from "@/lib/askUserOptions";
import { useDocumentStore } from "@/store/document";

interface Props {
  runId: string;
  // Map of field name → question text. Mirror of
  // store.Checkpoint.InteractionQuestions / human_input_requested
  // event payload.
  questions: Record<string, unknown>;
  // Optional one-line description that the agent surfaced on pause
  // (e.g. "Awaiting your approval to merge"). Comes from event data.
  message?: string;
  // Overrides the workflow source sent with the resume. Run-console
  // callers omit it and the editor buffer (currentSource) is used. The
  // board caller passes `null` to send NO source — the operator isn't
  // editing this run's workflow, so the server must fall back to the
  // run's persisted FilePath instead of resuming against an unrelated
  // editor buffer.
  sourceOverride?: string | null;
  onSubmitted?: () => void;
  // A pipeline-board batch keeps answers as drafts until its final Send
  // action. The run console leaves this unset and retains the normal
  // immediate-resume behaviour.
  onStage?: (submission: StagedPauseSubmission) => void;
}

export interface StagedPauseSubmission {
  answers: Record<string, unknown>;
  source?: string;
  force?: boolean;
}

const ASK_USER_KEY = "ask_user_response";

type ForceRetry =
  | { kind: "form" }
  | { kind: "decision"; decision: string; interactionId?: string };

// The most identifying argument of a tool call, for compact display.
function briefInput(input?: Record<string, unknown>): string {
  if (!input) return "";
  for (const k of ["command", "file_path", "path", "url", "pattern", "query"]) {
    const v = input[k];
    if (typeof v === "string" && v) return v;
  }
  try {
    return JSON.stringify(input);
  } catch {
    return "";
  }
}

export default function PauseForm({
  runId,
  questions,
  message,
  sourceOverride,
  onSubmitted,
  onStage,
}: Props) {
  const canAct = useRunCanAct();
  const marker = useMemo(() => permissionMarker(questions ?? {}), [questions]);
  const options = useMemo(() => askUserOptions(questions ?? {}), [questions]);
  // Reserved (underscore) keys are runtime plumbing (options payload,
  // permission marker, queued-messages stash) — never render them as
  // answerable fields.
  const fieldNames = useMemo(
    () => Object.keys(questions ?? {}).filter((k) => !isReservedQuestionKey(k)),
    [questions],
  );
  const [values, setValues] = useState<Record<string, string>>(() =>
    Object.fromEntries(fieldNames.map((k) => [k, ""])),
  );
  // Reset draft/error/retry state when the question payload changes (e.g. a
  // second pause on the same run, including reserved-only permission prompts)
  // or when navigation reuses the component for another run. The lazy values
  // initialiser above runs once; without this, old values or an old one-click
  // decision can leak into the next resume.
  const questionKey = useMemo(
    () => JSON.stringify(questions ?? {}),
    [questions],
  );
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // The last attempt the server rejected because the workflow source changed.
  // Form retries deliberately read the live values state when clicked, while
  // one-click decisions retain the exact permission/option token selected.
  const [forceRetry, setForceRetry] = useState<ForceRetry | null>(null);
  useEffect(() => {
    setValues(Object.fromEntries(fieldNames.map((k) => [k, ""])));
    setError(null);
    setForceRetry(null);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [runId, questionKey]);
  const currentSource = useDocumentStore((s) => s.currentSource);
  // An explicit prop (including null) wins over the editor buffer; null →
  // undefined so the resume carries no source and the server falls back to
  // the run's persisted FilePath.
  const resolvedSource =
    (sourceOverride !== undefined ? sourceOverride : currentSource) ?? undefined;

  const onChange = (name: string, next: string) => {
    setValues((prev) => ({ ...prev, [name]: next }));
  };

  const onSubmit = async (answers?: Record<string, string>, force = false) => {
    const payload = answers ?? values;
    if (onStage) {
      onStage({ answers: payload, source: resolvedSource, ...(force ? { force: true } : {}) });
      onSubmitted?.();
      return;
    }
    setBusy(true);
    setError(null);
    setForceRetry(null);
    try {
      // The runtime accepts a generic answers map; values are passed
      // through to the resumed node's inputs. Strings are the safest
      // common type for an ad-hoc pause UI.
      await resumeRun(runId, {
        answers: payload,
        source: resolvedSource,
        ...(force ? { force: true } : {}),
      });
      onSubmitted?.();
    } catch (e) {
      const msg = errorMessage(e);
      setError(msg);
      if (isForceResumeRequiredError(e)) setForceRetry({ kind: "form" });
    } finally {
      setBusy(false);
    }
  };

  // Single-string answer under the ask_user key. Used by the permission
  // approval buttons ("allow"/"allow always"/"deny" become a grant rule
  // or refusal) and by the structured-options buttons (the picked
  // option's id, or typed free text).
  const decide = async (
    decision: string,
    force = false,
    interactionId = !force && typeof questions?._approval_interaction_id === "string"
      ? questions._approval_interaction_id
      : undefined,
  ) => {
    const answers = {
      [ASK_USER_KEY]: decision,
      ...(interactionId ? { _approval_interaction_id: interactionId } : {}),
    };
    if (onStage) {
      onStage({
        answers,
        source: resolvedSource,
        ...(force ? { force: true } : {}),
      });
      onSubmitted?.();
      return;
    }
    setBusy(true);
    setError(null);
    setForceRetry(null);
    try {
      await resumeRun(runId, {
        answers,
        source: resolvedSource,
        ...(force ? { force: true } : {}),
      });
      onSubmitted?.();
    } catch (e) {
      const msg = errorMessage(e);
      setError(msg);
      if (isForceResumeRequiredError(e)) {
        setForceRetry({ kind: "decision", decision, interactionId });
      }
    } finally {
      setBusy(false);
    }
  };

  // Shared "replay with force" affordance rendered next to every error spot.
  // A normal form submits its values as they exist at click time; decide()
  // preserves the exact one-click permission/option token from the rejection.
  const forceRetryButton = forceRetry && (
    <div className="flex items-center gap-2">
      <Button
        variant="primary"
        size="sm"
        disabled={busy}
        onClick={() => {
          if (forceRetry.kind === "decision") {
            void decide(forceRetry.decision, true, forceRetry.interactionId);
          } else {
            void onSubmit(undefined, true);
          }
        }}
      >
        Resume with updated workflow (force)
      </Button>
      <span className="text-micro text-fg-subtle">
        Replays your answer against the current workflow source.
      </span>
    </div>
  );

  // A reader, or a view whose run was lost (scope_lost), resumes nothing:
  // the read-only note replaces the form.
  if (!canAct) {
    return (
      <p className="text-body text-fg-muted" role="note">
        This pause waits on a member of the run&apos;s team — you cannot answer it from this view.
      </p>
    );
  }

  if (marker) {
    const prompt = String(questions[ASK_USER_KEY] ?? "");
    const arg = typeof marker.exact_input_json === "string"
      ? marker.exact_input_json
      : briefInput(marker.input);
    return (
      <div className="space-y-3">
        {message && <p className="text-fg-muted text-micro">{message}</p>}
        <div className="rounded-md border border-warning/40 bg-warning-soft p-3 space-y-2">
          <div className="text-micro font-medium text-fg-default">
            🔐 Approval required: <code>{marker.tool}</code>
          </div>
          {arg && (
            <pre className="text-caption text-fg-muted whitespace-pre-wrap break-all max-h-32 overflow-auto m-0">
              {arg}
            </pre>
          )}
          {!arg && prompt && (
            <div className="text-caption text-fg-muted whitespace-pre-wrap">{prompt}</div>
          )}
        </div>
        {error && (
          <p className="text-danger-fg text-micro" role="alert">
            {error}
          </p>
        )}
        {forceRetryButton}
        <div className="flex flex-wrap gap-2">
          <Button variant="primary" size="sm" loading={busy} onClick={() => void decide("allow")}>
            Allow once
          </Button>
          <Button variant="secondary" size="sm" disabled={busy} onClick={() => void decide("allow always")}>
            Allow always
          </Button>
          <Button variant="danger" size="sm" disabled={busy} onClick={() => void decide("deny")}>
            Deny
          </Button>
        </div>
      </div>
    );
  }

  // Structured ask_user options: clickable choices (click = submit), plus
  // an optional free-text path when the tool call allowed it.
  if (options.length > 0) {
    const prompt = String(questions[ASK_USER_KEY] ?? "");
    const allowFree = askUserAllowsFreeText(questions);
    const freeDraft = values[ASK_USER_KEY] ?? "";
    return (
      <div className="space-y-3">
        {message && <p className="text-fg-muted text-micro">{message}</p>}
        {prompt && (
          <div className="text-caption text-fg-default whitespace-pre-wrap">{prompt}</div>
        )}
        <div className="flex flex-wrap gap-2">
          {options.map((o) => (
            <Button
              key={o.id}
              variant="secondary"
              size="sm"
              disabled={busy}
              onClick={() => void decide(o.id)}
            >
              {o.label}
            </Button>
          ))}
        </div>
        {allowFree && (
          <form
            onSubmit={(e) => {
              e.preventDefault();
              if (freeDraft.trim()) void decide(freeDraft);
            }}
            className="space-y-2"
          >
            <Textarea
              value={freeDraft}
              onChange={(e) => onChange(ASK_USER_KEY, e.target.value)}
              rows={2}
              spellCheck={false}
              className="text-micro"
              placeholder="Or type a custom answer…"
            />
            <Button type="submit" variant="primary" size="sm" loading={busy} disabled={!freeDraft.trim()}>
              Send
            </Button>
          </form>
        )}
        <div role="status" aria-live="polite">
          {error && (
            <p className="text-danger-fg text-micro" role="alert">
              {error}
            </p>
          )}
        </div>
        {forceRetryButton}
      </div>
    );
  }

  if (fieldNames.length === 0) {
    return (
      <div className="space-y-3">
        {message && (
          <p className="text-fg-muted text-micro">{message}</p>
        )}
        <p className="text-fg-subtle text-micro">
          This run paused without specific questions. Resume to continue.
        </p>
        <Button
          variant="primary"
          size="sm"
          onClick={() => void onSubmit()}
          loading={busy}
        >
          Resume
        </Button>
        <div role="status" aria-live="polite">
          {error && (
            <p className="text-danger-fg text-micro" role="alert">
              {error}
            </p>
          )}
        </div>
        {forceRetryButton}
      </div>
    );
  }

  return (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        void onSubmit();
      }}
      className="space-y-3"
    >
      {!onStage && <ResumeEffect runId={runId} />}
      {message && <p className="text-fg-muted text-micro">{message}</p>}
      {fieldNames.map((name) => {
        const prompt = String(questions[name] ?? "");
        return (
          <label key={name} className="block space-y-1">
            <div className="text-micro font-medium text-fg-default">{name}</div>
            {prompt && (
              <div className="text-caption text-fg-subtle whitespace-pre-wrap">
                {prompt}
              </div>
            )}
            <Textarea
              value={values[name] ?? ""}
              onChange={(e) => onChange(name, e.target.value)}
              rows={prompt.length > 80 ? 4 : 2}
              spellCheck={false}
              className="text-micro"
            />
          </label>
        );
      })}
      {error && (
        <p className="text-danger-fg text-micro" role="alert">
          {error}
        </p>
      )}
      {forceRetryButton}
      <div className="flex gap-2">
        <Button type="submit" variant="primary" size="sm" loading={busy}>
          {onStage ? "Prepare response" : "Submit & Resume"}
        </Button>
      </div>
    </form>
  );
}

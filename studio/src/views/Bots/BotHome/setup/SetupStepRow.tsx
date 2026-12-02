import type { ReactNode } from "react";
import { ChevronRight } from "lucide-react";

import type { SetupStepBase, SetupStepID } from "@/api/botSetup";
import { Button, InlineBanner } from "@/components/ui";

import { STATE_META, STEP_TITLES } from "./setupModel";

/** One row of the setup checklist: its verdict, its summary, and — open —
 *  the body where the step is done. */
export default function SetupStepRow({
  id,
  index,
  step,
  open,
  onToggle,
  onRetry,
  children,
}: {
  id: SetupStepID;
  index: number;
  step: SetupStepBase;
  open: boolean;
  onToggle: () => void;
  onRetry: () => void;
  children: ReactNode;
}) {
  const meta = STATE_META[step.state];
  const bodyID = `setup-step-${id}`;
  return (
    <li className="border-t border-border-subtle first:border-t-0" data-step={id} data-state={step.state}>
      <button
        type="button"
        onClick={onToggle}
        aria-expanded={open}
        aria-controls={bodyID}
        className="flex w-full items-center gap-2 px-4 py-2.5 text-left hover:bg-surface-2 focus:outline-none focus-visible:ring-1 focus-visible:ring-accent"
      >
        <span aria-hidden className={`w-4 shrink-0 text-center font-semibold ${meta.className}`}>
          {meta.glyph}
        </span>
        <span className="sr-only">{meta.label}:</span>
        <span className="w-28 shrink-0 text-sm font-medium text-fg-default">
          {index} {STEP_TITLES[id]}
        </span>
        <span className="min-w-0 flex-1 text-xs text-fg-muted">{step.summary}</span>
        <ChevronRight
          size={14}
          aria-hidden
          className={`shrink-0 text-fg-subtle transition-transform duration-[var(--motion-fast)] ${open ? "rotate-90" : ""}`}
        />
      </button>
      {open && (
        <div id={bodyID} className="space-y-3 px-4 pb-3 pl-10">
          {step.error && (
            <InlineBanner
              tone="warning"
              layout="inline"
              title="This step could not be checked"
              action={
                <Button variant="secondary" size="sm" onClick={onRetry}>
                  Retry
                </Button>
              }
            >
              {step.error}
            </InlineBanner>
          )}
          {children}
        </div>
      )}
    </li>
  );
}

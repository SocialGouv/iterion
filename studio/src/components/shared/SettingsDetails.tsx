import type { ReactNode } from "react";

/** Native disclosure: collapsing never unmounts a form or discards its draft. */
export function SettingsDetails({ title, description, feedback, children }: {
  title: string;
  description?: string;
  feedback?: string | null;
  children: ReactNode;
}) {
  return (
    <details className="min-w-0 border-t border-border-subtle py-3">
      <summary className="cursor-pointer rounded py-2 text-sm font-medium text-fg-default focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-accent">
        {title}
        {description && <> <span className="ml-2 font-normal text-fg-muted">{description}</span></>}
        <span className="ml-2 text-xs font-normal" role="status">{feedback}</span>
      </summary>
      <div className="mt-3 min-w-0 space-y-4">{children}</div>
    </details>
  );
}

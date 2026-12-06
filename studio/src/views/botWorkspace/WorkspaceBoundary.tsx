import type { ReactNode } from "react";
import { Link, useSearch } from "wouter";
import { useAuth } from "@/auth/AuthContext";
import { InlineBanner } from "@/components/ui";
import { botWorkspaceHref, workspaceFromSearch, type BotWorkspaceContext } from "./context";

/** A satellite keeps the navigation context, never changes its own write scope.
 * Refuse a stale team before mounting an editor that reads the active team. */
export default function WorkspaceBoundary({ children }: { children: ReactNode }) {
  const context = workspaceFromSearch(useSearch());
  return context ? <BoundSatellite context={context}>{children}</BoundSatellite> : children;
}

function BoundSatellite({ context, children }: { context: BotWorkspaceContext; children: ReactNode }) {
  const { activeTeamID } = useAuth();
  if (activeTeamID !== context.team) return <div className="p-4"><InlineBanner tone="warning" title="Workspace team changed">Switch back to the workspace's team to continue. This view has not been opened in another team's context.</InlineBanner></div>;
  return <div className="flex h-full min-h-0 flex-col">
    <div className="shrink-0 border-b border-border-subtle px-4 py-2 text-sm">
      <Link href={botWorkspaceHref(context)} className="text-accent-text underline underline-offset-2">← Back to {context.bot} workspace</Link>
      <span className="ml-3 text-fg-muted">{context.target === "all" ? "All contexts" : context.target === "none" ? "No repository" : "Selected repository installation"}</span>
    </div>
    <div className="min-h-0 flex-1">{children}</div>
  </div>;
}

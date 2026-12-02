import { Link } from "wouter";

import type { BotEntryWithSchema } from "@/api/bots";
import { type ForgeTeamRepo, forgeTeamRepoKey } from "@/api/forgeConnections";
import BotIdentity from "@/components/shared/BotIdentity";
import { Badge, Button, Checkbox, EmptyState, InlineBanner, Skeleton } from "@/components/ui";
import { connectionStatusLabel } from "@/views/teams/tabs/integrations/connectionLabels";

import { splitBotsByOrigin } from "./model";

/** Bot-first: the team's connected repositories, several at once. */
export function RepoTargetStep({
  botLabel,
  botName,
  repos,
  loading,
  error,
  onRetry,
  selected,
  onToggle,
  connectHref,
}: {
  botLabel: string;
  botName: string;
  repos: ForgeTeamRepo[];
  loading: boolean;
  error: string | null;
  onRetry: () => void;
  selected: string[];
  onToggle: (key: string) => void;
  /** The connect wizard, coming back to this flow once a forge is wired. */
  connectHref: string;
}) {
  if (error) {
    return (
      <InlineBanner
        tone="danger"
        title="Couldn't load the team's repositories"
        action={
          <Button variant="secondary" size="sm" onClick={onRetry}>
            Retry
          </Button>
        }
      >
        {error}
      </InlineBanner>
    );
  }
  if (loading && repos.length === 0) {
    return (
      <div className="space-y-2" role="status" aria-label="Loading repositories">
        <Skeleton className="h-10 w-full" />
        <Skeleton className="h-10 w-full" />
      </div>
    );
  }
  if (repos.length === 0) {
    return (
      <EmptyState
        title="No connected repositories"
        message={`Connect a GitHub or GitLab repository first — you come back here to add ${botLabel} to it.`}
        action={
          <Link href={connectHref}>
            <Button variant="primary" size="sm">
              Connect GitHub/GitLab…
            </Button>
          </Link>
        }
      />
    );
  }
  return (
    <div className="space-y-3">
      <p className="text-xs text-fg-muted">
        Pick the repositories {botLabel} should work on.
      </p>
      <ul className="space-y-1.5">
        {repos.map((r) => {
          const key = forgeTeamRepoKey(r);
          const already = r.bot_ids.includes(botName);
          const id = `add-repo-${key.replace(/[^A-Za-z0-9_-]/g, "-")}`;
          const unhealthy =
            r.connection_status && r.connection_status !== "active" ? r.connection_status : null;
          return (
            <li
              key={key}
              className="flex items-center gap-2 rounded-[var(--radius-lg)] border border-border-default bg-surface-1 px-3 py-2"
            >
              <Checkbox
                id={id}
                checked={already || selected.includes(key)}
                disabled={already}
                onChange={() => onToggle(key)}
              />
              <label htmlFor={id} className="flex min-w-0 flex-1 flex-wrap items-center gap-2">
                <span className="font-mono text-sm text-fg-default">{r.repo_full_name}</span>
                <Badge variant="neutral" size="sm">
                  {r.provider}
                </Badge>
                {unhealthy && (
                  <Badge variant="warning" size="sm">
                    ⚠ {connectionStatusLabel(unhealthy)}
                  </Badge>
                )}
                {already && (
                  <Badge variant="success" size="sm">
                    Already added
                  </Badge>
                )}
              </label>
            </li>
          );
        })}
      </ul>
      <p className="text-caption text-fg-muted">
        Repository not listed?{" "}
        <Link href={connectHref} className="text-accent-text underline">
          Connect GitHub/GitLab…
        </Link>
      </p>
    </div>
  );
}

/** Repo-first: the repo-capable bots, the team's own first, then the catalog. */
export function BotTargetStep({
  repo,
  bots,
  loading,
  selected,
  onToggle,
}: {
  repo: ForgeTeamRepo | null;
  bots: BotEntryWithSchema[];
  loading: boolean;
  selected: string[];
  onToggle: (name: string) => void;
}) {
  if (loading && bots.length === 0) {
    return (
      <div className="space-y-2" role="status" aria-label="Loading bots">
        <Skeleton className="h-12 w-full" />
        <Skeleton className="h-12 w-full" />
      </div>
    );
  }
  if (bots.length === 0) {
    return (
      <EmptyState
        title="No repo-installable bots"
        message="A bot needs an invocations: block in its manifest to be added to a repository."
      />
    );
  }
  const { team, catalog } = splitBotsByOrigin(bots);
  return (
    <div className="space-y-4">
      {(
        [
          ["Team bots", team],
          ["Catalog", catalog],
        ] as const
      ).map(([title, list]) =>
        list.length === 0 ? null : (
          <section key={title} className="space-y-1.5">
            <h3 className="text-caption font-semibold uppercase tracking-wider text-fg-muted">
              {title}
            </h3>
            <ul className="space-y-1.5">
              {list.map((b) => {
                const already = !!repo?.bot_ids.includes(b.name);
                const id = `add-bot-${b.name}`;
                return (
                  <li
                    key={b.name}
                    className="flex items-start gap-2 rounded-[var(--radius-lg)] border border-border-default bg-surface-1 px-3 py-2"
                  >
                    <Checkbox
                      id={id}
                      aria-label={already ? `${b.name} (already added)` : `Add ${b.name}`}
                      checked={already || selected.includes(b.name)}
                      disabled={already}
                      onChange={() => onToggle(b.name)}
                      className="mt-1"
                    />
                    <BotIdentity
                      bot={b}
                      clampDescription
                      className="min-w-0 flex-1"
                      nameExtras={
                        already && (
                          <Badge variant="success" size="sm">
                            Already added
                          </Badge>
                        )
                      }
                    />
                  </li>
                );
              })}
            </ul>
          </section>
        ),
      )}
    </div>
  );
}

import { useEffect, useMemo } from "react";
import { Link } from "wouter";

import type { BotEntryWithSchema } from "@/api/bots";
import type { ForgeConnection, ForgeTeamRepo } from "@/api/forgeConnections";
import { Badge, Card, InlineBanner, Skeleton } from "@/components/ui";
import { forgeLabel } from "@/lib/forge";
import { hookBaseProblem, hookDeliveryAddress } from "@/lib/hookBase";
import { humanizeCron } from "@/lib/humanizeCron";
import { hasSchedule } from "@/lib/triggers";
import { ProjectBotIdentity } from "@/views/teams/tabs/integrations/ProjectBotIdentity";

import { type EnablePreviewModel, buildEnablePreviewModel } from "./model";
import { BotCronField, RepoSettingsFields } from "./RepoBotsSettings";
import {
  type RepoEnablePlan,
  type RepoSettingsDraft,
  useRepoEnablePlan,
} from "./useRepoEnablePlan";

export interface RepoCardProps {
  teamID: string;
  repo: ForgeTeamRepo;
  /** The repo's connection, once the team's list is read (its pinned
   *  webhook base keys the preview). */
  connection: ForgeConnection | undefined;
  /** Entries of the bots being added (crons come from their manifests). */
  bots: BotEntryWithSchema[];
  botIDs: string[];
  draft: RepoSettingsDraft;
  onDraftChange: (update: (d: RepoSettingsDraft) => RepoSettingsDraft) => void;
  /** Reports this repo's plan (under planKey) to the drawer, which enables
   *  every repo. */
  planKey: string;
  onPlan: (key: string, plan: RepoEnablePlan) => void;
  busy: boolean;
}

function fieldKeyOf(repo: ForgeTeamRepo): string {
  return `${repo.connection_id}-${repo.repo_full_name}`.replace(/[^A-Za-z0-9_-]/g, "-");
}

function usePlanFor(p: RepoCardProps): RepoEnablePlan {
  const conn = useMemo(
    () => ({
      id: p.repo.connection_id,
      webhook_base_url: p.connection?.webhook_base_url,
    }),
    [p.repo.connection_id, p.connection?.webhook_base_url],
  );
  const plan = useRepoEnablePlan({
    teamID: p.teamID,
    conn,
    repo: p.repo.repo_full_name,
    bots: p.bots,
    selectedBots: p.botIDs,
    draft: p.draft,
  });
  const { onPlan, planKey } = p;
  // The plan is a fresh object every render; what it decides is its
  // readiness and its request, so the report follows those.
  const signature = JSON.stringify([plan.ready, plan.request]);
  useEffect(() => {
    onPlan(planKey, plan);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [onPlan, planKey, signature]);
  return plan;
}

function CardHeader({ repo, botIDs }: { repo: ForgeTeamRepo; botIDs: string[] }) {
  return (
    <header className="flex flex-wrap items-center gap-2">
      <span className="font-mono text-sm font-medium text-fg-default">{repo.repo_full_name}</span>
      <Badge variant="neutral" size="sm">
        {repo.provider}
      </Badge>
      <span className="text-caption text-fg-muted">+ {botIDs.join(", ")}</span>
    </header>
  );
}

/** Settings step: one repo's cron, merge gate and label filter. */
export function RepoSettingsCard(p: RepoCardProps) {
  const plan = usePlanFor(p);
  const scheduled = p.bots.filter((b) => p.botIDs.includes(b.name) && hasSchedule(b));
  return (
    <Card className="space-y-3">
      <CardHeader repo={p.repo} botIDs={p.botIDs} />
      {scheduled.map((b) => (
        <div key={b.name} className="max-w-sm">
          <BotCronField bot={b} draft={p.draft} onDraftChange={p.onDraftChange} disabled={p.busy} />
        </div>
      ))}
      <RepoSettingsFields
        plan={plan}
        conn={{ id: p.repo.connection_id, provider: p.repo.provider }}
        repo={p.repo.repo_full_name}
        draft={p.draft}
        onDraftChange={p.onDraftChange}
        busy={p.busy}
        fieldKey={fieldKeyOf(p.repo)}
      />
    </Card>
  );
}

/** Review step: the dry run of one repo, and what Enable will send for it. */
export function RepoReviewCard(
  p: RepoCardProps & {
    secretNames: string[] | null;
    /** Where a missing secret is bound: the bot's setup, secrets step. */
    secretsHref: (botID: string) => string;
  },
) {
  const plan = usePlanFor(p);
  const model = useMemo(
    () => buildEnablePreviewModel(plan.preview, p.secretNames),
    [plan.preview, p.secretNames],
  );
  const crons = Object.entries(plan.request.crons);
  const labels = plan.request.labelAllowlist;
  return (
    <Card className="space-y-3">
      <CardHeader repo={p.repo} botIDs={p.botIDs} />
      {plan.previewLoading ? (
        <div className="space-y-1.5" role="status" aria-label="Computing what this selection will subscribe to">
          <Skeleton className="h-4 w-2/3" />
          <Skeleton className="h-4 w-1/2" />
        </div>
      ) : plan.previewError ? (
        // This Enable registers the hook — and on a repo already enabled,
        // moves it to the connection's pinned base. Without the preview the
        // screen can name neither that address nor what the bot subscribes
        // to, so it provisions nothing.
        <InlineBanner tone="warning" layout="inline">
          What enabling this bot would provision could not be read ({plan.previewError}) —
          Enable stays out until it can.
        </InlineBanner>
      ) : (
        model && (
          <PreviewPanel model={model} provider={p.repo.provider} secretsHref={p.secretsHref} />
        )
      )}
      <ul className="space-y-0.5 text-xs text-fg-muted">
        {crons.map(([bot, cron]) => (
          <li key={bot}>
            Schedule for <span className="font-mono">{bot}</span>:{" "}
            <span className="font-mono text-fg-default">{cron}</span> ({humanizeCron(cron)})
          </li>
        ))}
        {plan.offersPosture && (
          <li>
            Merge gate:{" "}
            <span className="text-fg-default">{p.draft.gateOn ? "Gate merges" : "Advisory only"}</span>
          </li>
        )}
        {labels !== undefined && (
          <li>
            Issue-label filter:{" "}
            <span className="font-mono text-fg-default">
              {labels.length === 0 ? "removed — any declared label starts the bots" : labels.join(", ")}
            </span>
          </li>
        )}
      </ul>
    </Card>
  );
}

// PreviewPanel renders the dry-run: events, token scopes, slash-commands,
// secret bindings (missing ones flagged), identity, the address the hook is
// registered under, conflicts. Sections with no data are simply omitted.
function PreviewPanel({
  model,
  provider,
  secretsHref,
}: {
  model: EnablePreviewModel;
  provider: string;
  secretsHref: (botID: string) => string;
}) {
  const wording = forgeLabel(provider);
  // Adding a bot provisions the repo, which registers (or moves) the hook:
  // the address it will be delivered to is a consequence of this write, read
  // from the same table the settings read.
  const hookBaseIssue = model.hookBaseUrl === null ? null : hookBaseProblem(model.hookBaseUrl);
  return (
    <div className="rounded-[var(--radius-lg)] border border-border-subtle bg-surface-1 p-3 text-xs space-y-2.5">
      {model.events.length > 0 && (
        <PreviewSection title="Will subscribe to">
          <span className="flex flex-wrap gap-1">
            {model.events.map((e) => (
              <Badge key={e} variant="neutral" size="sm">
                <span className="font-mono">{e}</span>
              </Badge>
            ))}
          </span>
        </PreviewSection>
      )}

      {model.scopes.length > 0 && (
        <PreviewSection title="Required token scopes">
          <ul className="space-y-0.5">
            {model.scopes.map((s) => (
              <li key={s.scope}>
                <span className="font-mono text-fg-default">{s.scope}</span>
                {s.reason && <span className="text-fg-muted"> — {s.reason}</span>}
              </li>
            ))}
          </ul>
        </PreviewSection>
      )}

      {model.commands.length > 0 && (
        <PreviewSection title={`${wording.noun} slash-commands`}>
          <ul className="space-y-0.5">
            {model.commands.map((c) => (
              <li key={`${c.command}:${c.botId}`}>
                <span className="font-mono text-fg-default">/{c.command}</span>
                <span className="text-fg-muted"> → {c.botId}</span>
              </li>
            ))}
          </ul>
        </PreviewSection>
      )}

      {model.secrets.length > 0 && (
        <PreviewSection title="Secrets">
          <ul className="space-y-1">
            {model.secrets.map((s) => (
              <li key={`${s.botId}:${s.secret}`} className="flex flex-wrap items-center gap-1.5">
                <span className="font-mono text-fg-default">{s.secret}</span>
                <span className="text-fg-muted">for {s.botId}</span>
                {s.missing && (
                  <span className="text-warning-fg">
                    ⚠ not found in team secrets —{" "}
                    <Link href={secretsHref(s.botId)} className="text-accent-text underline">
                      bind it
                    </Link>
                  </span>
                )}
              </li>
            ))}
          </ul>
        </PreviewSection>
      )}

      {model.identity && (
        <PreviewSection title="Will post as">
          {model.identity.projectBot ? (
            <ProjectBotIdentity handle={model.identity.handle} />
          ) : (
            <span className="text-fg-default">@{model.identity.handle}</span>
          )}
          {model.identity.baseUrl && !(model.identity.projectBot && !model.identity.handle) && (
            <span className="text-fg-muted"> on {model.identity.baseUrl}</span>
          )}
        </PreviewSection>
      )}

      {model.hookBaseUrl !== null && (
        <PreviewSection title="Will deliver to:">
          {hookBaseIssue === null ? (
            <span className="font-mono text-fg-default">
              {hookDeliveryAddress(model.hookBaseUrl, provider)}
            </span>
          ) : (
            <span className="text-warning-fg">
              {hookBaseIssue}; pin a base URL on{" "}
              <Link href="/integrations" className="text-accent-text underline">
                the connection
              </Link>
              .
            </span>
          )}
        </PreviewSection>
      )}

      {model.hasConflicts && (
        <div className="space-y-1">
          {model.conflicts.map((c) => (
            <InlineBanner key={c} tone="danger" layout="inline">
              {c}
            </InlineBanner>
          ))}
        </div>
      )}
    </div>
  );
}

function PreviewSection({ title, children }: { title: string; children: React.ReactNode }) {
  return (
    <div>
      <div className="text-caption font-semibold uppercase tracking-wider text-fg-subtle mb-0.5">
        {title}
      </div>
      {children}
    </div>
  );
}

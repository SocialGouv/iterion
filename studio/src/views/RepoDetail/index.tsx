import { useCallback, useEffect, useMemo, useState } from "react";

import { useQueryClient } from "@tanstack/react-query";
import { Link, useParams, useSearch, useLocation } from "wouter";

import { FeatureUnavailableError } from "@/api/client";
import {
  disableForgeIntegration,
  launchVarsRefusalOf,
  updateForgeRepoBots,
  forgeTeamRepoKey,
  listForgeIntegrations,
  type ForgeIntegration,
  type ForgeTeamRepo,
  type LaunchVarsRefusal,
} from "@/api/forgeConnections";
import { listTeamSchedules, type ScheduledBot } from "@/api/schedules";
import { listTriggers, type TriggerSubscription } from "@/api/triggers";
import BotIdentity from "@/components/shared/BotIdentity";
import { useHeaderSlot } from "@/components/shared/useHeaderSlot";
import {
  Badge,
  Button,
  Card,
  EmptyState,
  InlineBanner,
  Select,
  Spinner,
} from "@/components/ui";
import { useActiveRepo } from "@/hooks/useActiveRepo";
import { useAsyncAction } from "@/hooks/useAsyncAction";
import { useCanManageTeam } from "@/hooks/useCanManageTeam";
import { useConfirm } from "@/hooks/useConfirm";
import { errorMessage } from "@/lib/errorHints";
import { forgeLabel } from "@/lib/forge";
import { humanizeCron } from "@/lib/humanizeCron";
import { mergeGateEnabled } from "@/lib/mergeGate";
import { useBotsStore } from "@/store/bots";
import { useServerInfoStore } from "@/store/serverInfo";
import BotLaunchLink from "@/views/Bots/BotLaunchLink";
import AddToRepoDrawer from "@/views/addToRepo/AddToRepoDrawer";
import { addQueryString } from "@/views/addToRepo/model";
import { formatNextFire } from "@/views/Triggers/scheduleModel";
import TriggerList from "@/views/Triggers/TriggerList";
import LaunchVarsRefusalBanner from "@/views/RepoDetail/LaunchVarsRefusalBanner";
import InstallationOverrides from "@/views/botWiring/InstallationOverrides";
import InstallationSecrets from "@/views/botWiring/InstallationSecrets";
import ResourceAudit from "@/views/botWiring/ResourceAudit";
import { wiringHref, installationHref, declaredOverrides } from "@/views/botWiring/model";
import { SettingsDetails } from "@/components/shared/SettingsDetails";
import { botWorkspaceHref, withBotWorkspace, workspaceFromSearch } from "@/views/botWorkspace/context";

import {
  integrationForRepo,
  repoSummary,
  schedulesForRepo,
  triggersForRepo,
} from "./model";
import { decodeRepoKey, repoDetailPath } from "./repoKey";

/**
 * RepoDetailView — /repos/:key — one connected repository's home:
 * identity + connection health, the bots bound to it (with their
 * webhook events and launch/unbind actions), its schedules, and its
 * repo-scoped automations. The key is the RepoSwitcher's stable repo
 * identity (forgeTeamRepoKey), URL-encoded as one path segment.
 */
export default function RepoDetailView() {
  const params = useParams<{ key: string }>();
  const requestedInstallation = new URLSearchParams(useSearch()).get("installation");
  const key = decodeRepoKey(params.key ?? "");
  const { repos, loading, enabled, teamID } = useActiveRepo();
  const repo = useMemo(
    () => repos.find((r) => forgeTeamRepoKey(r) === key && (!requestedInstallation || r.integration_id === requestedInstallation)) ?? null,
    [repos, key, requestedInstallation],
  );

  useHeaderSlot({
    left: (
      <span className="flex items-center gap-1.5 text-xs font-medium text-fg-default">
        <Link
          href="/integrations"
          className="text-fg-muted hover:text-fg-default hover:underline"
        >
          Integrations
        </Link>
        <span className="text-fg-subtle">/</span>
        <span className="font-mono">{repo?.repo_full_name ?? "Repository"}</span>
      </span>
    ),
  });

  if (!enabled) {
    return (
      <div className="p-6">
        <EmptyState
          title="No connected repositories"
          message="Connected repositories are a cloud feature — sign in to a cloud team to add bots to a repo."
        />
      </div>
    );
  }
  if (!repo) {
    if (loading) {
      return (
        <div className="flex items-center gap-2 p-6 text-sm text-fg-muted">
          <Spinner /> Loading repository…
        </div>
      );
    }
    return (
      <div className="p-6">
        <EmptyState
          title="Repository not connected"
          message="This repository isn't connected to the team (it may have been disconnected)."
          action={
            <Link href="/integrations">
              <Button variant="secondary" size="sm">
                Open Integrations
              </Button>
            </Link>
          }
        />
      </div>
    );
  }
  return <RepoDetail key={JSON.stringify([teamID, forgeTeamRepoKey(repo), repo.integration_id])} repo={repo} teamID={teamID ?? ""} />;
}

function connectionStatusMeta(
  status: ForgeTeamRepo["connection_status"],
): { tone: "success" | "warning" | "danger"; label: string } | null {
  if (!status) return null;
  if (status === "active") return { tone: "success", label: "connection active" };
  if (status === "needs_reauth" || status === "degraded") {
    return { tone: "warning", label: `connection ${status}` };
  }
  return { tone: "danger", label: `connection ${status}` };
}

function RepoDetail({ repo, teamID }: { repo: ForgeTeamRepo; teamID: string }) {
  const canManage = useCanManageTeam(teamID);
  const search = useSearch();
  const botParam = new URLSearchParams(search).get("bot") ?? "";
  const workspace = workspaceFromSearch(search);
  const [secretsOpen, setSecretsOpen] = useState(false);
  const [, navigate] = useLocation();
  const navigateToBot = (bot: string) => { if (integration) {
    const href = installationHref(integration, bot || undefined);
    navigate(workspace && bot ? withBotWorkspace(href, { ...workspace, bot }) : href);
  } };
  const { confirm, dialog } = useConfirm();
  const action = useAsyncAction();
  const qc = useQueryClient();

  const bots = useBotsStore((s) => s.bots);
  const fetchBots = useBotsStore((s) => s.fetch);
  useEffect(() => {
    void fetchBots();
  }, [fetchBots]);

  const [integrations, setIntegrations] = useState<ForgeIntegration[] | null>(null);
  const [schedules, setSchedules] = useState<ScheduledBot[] | null>(null);
  const [subs, setSubs] = useState<TriggerSubscription[] | null>(null);
  const [triggersUnavailable, setTriggersUnavailable] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  const repoFullName = repo.repo_full_name;
  const triggersEnabled = useServerInfoStore((s) => s.info?.triggers_enabled ?? false);
  const reload = useCallback(async () => {
    if (!teamID) return;
    setErr(null);
    const results = await Promise.allSettled([
      listForgeIntegrations(teamID),
      listTeamSchedules(teamID),
      // Skip the round-trip (and its console 404) when the server
      // advertises no trigger store.
      triggersEnabled
        ? listTriggers({ repo: repoFullName })
        : Promise.reject(new FeatureUnavailableError("triggers")),
    ]);
    const [ints, scheds, triggers] = results;
    const failures: string[] = [];
    const settle = <T,>(
      r: PromiseSettledResult<T>,
      apply: (v: T) => void,
      onUnavailable: () => void,
    ) => {
      if (r.status === "fulfilled") {
        apply(r.value);
      } else if (r.reason instanceof FeatureUnavailableError) {
        onUnavailable();
      } else {
        failures.push(errorMessage(r.reason));
      }
    };
    settle(ints, setIntegrations, () => setIntegrations([]));
    settle(scheds, setSchedules, () => setSchedules([]));
    settle(triggers, setSubs, () => setTriggersUnavailable(true));
    if (failures.length > 0) setErr(failures.join(" · "));
  }, [teamID, repoFullName, triggersEnabled]);

  useEffect(() => {
    void reload();
  }, [reload]);

  const integration = useMemo(
    () => integrationForRepo(integrations ?? [], repo),
    [integrations, repo],
  );
  const installedBots = integration?.bot_ids ?? [];
  const listedBots = integration?.bot_ids ?? repo.bot_ids;
  const selectedBot = botParam || (installedBots.length === 1 ? installedBots[0] : "") || "";
  const botInScope = installedBots.includes(selectedBot);

  const repoSchedules = useMemo(
    () => schedulesForRepo(schedules ?? [], repo),
    [schedules, repo],
  );
  const repoTriggers = useMemo(
    () => triggersForRepo(subs ?? [], repo.repo_full_name),
    [subs, repo.repo_full_name],
  );

  const botEntryFor = useCallback(
    (id: string) => (bots ?? []).find((b) => b.name === id),
    [bots],
  );
  const botLabelFor = useCallback(
    (id: string) => botEntryFor(id)?.display_name?.trim() || id,
    [botEntryFor],
  );

  // Per-bot unbind: PATCH the integration down to the remaining bots
  // (replace semantics — webhook events and schedules narrow with it).
  // Removing the last bot deprovisions the whole integration, which also
  // tears down the forge webhook; the confirm says which one happens.
  const unbind = async (botId: string) => {
    if (!integration) return;
    const remaining = integration.bot_ids.filter((b) => b !== botId);
    const ok = await confirm({
      title: `Remove ${botLabelFor(botId)} from this repository?`,
      message:
        remaining.length > 0
          ? `${botLabelFor(botId)} stops reacting to ${repo.repo_full_name}. The ${remaining.length === 1 ? "other bot stays" : `${remaining.length} other bots stay`}.`
          : `${botLabelFor(botId)} is the last bot on ${repo.repo_full_name} — this also removes the iterion webhook from the repository.`,
      confirmLabel: "Remove",
      confirmVariant: "danger",
    });
    if (!ok) return;
    const done = await action.run(async () => {
      if (remaining.length > 0) {
        await updateForgeRepoBots(teamID, integration.id, remaining);
      } else {
        await disableForgeIntegration(teamID, integration.id);
      }
      return true;
    });
    if (done) {
      await reload();
      // Refresh the connected-repos aggregator (RepoSwitcher, Home, this
      // view's own not-found fallback) so the bot counts / unbound repo
      // update everywhere.
      void qc.invalidateQueries({ queryKey: ["team-forge-repos", teamID] });
    }
  };

  // Every launch_vars write of this page goes through writeLaunchVars: one
  // chokepoint, so a refusal is read the same way whichever knob provoked it
  // and the remedy is offered once instead of per card. A PATCH's launch_vars
  // is the EXACT desired set, so each caller spreads the integration's whole
  // map and changes one key — the bot set never travels (absent, it is kept
  // server-side; this page's snapshot would unbind a bot bound since it
  // loaded).
  const [refusal, setRefusal] = useState<{
    refusal: LaunchVarsRefusal;
    vars: Record<string, string>;
    send: (vars: Record<string, string>, replace?: boolean) => Promise<void>;
    busy: boolean;
  } | null>(null);
  const writeLaunchVars = useCallback(
    (setBusy: (v: boolean) => void) => {
      const send = async (vars: Record<string, string>, replace?: boolean) => {
        if (!integration) return;
        setBusy(true);
        setRefusal((r) => (r ? { ...r, busy: true } : r));
        try {
          // The replace gesture is the only caller that sends the flag, and it
          // sends it as the 7th argument so the ordinary write keeps its exact
          // shape (no `routing` key on a launch-vars-only PATCH).
          if (replace) {
            await updateForgeRepoBots(
              teamID,
              integration.id,
              undefined,
              undefined,
              vars,
              undefined,
              true,
            );
          } else {
            await updateForgeRepoBots(teamID, integration.id, undefined, undefined, vars);
          }
          setRefusal(null);
          await reload();
        } catch (e) {
          const named = launchVarsRefusalOf(e);
          if (named) {
            // A refusal that names a gesture is not a failure to display: keep
            // the exact write it refused so the gesture re-sends THAT, not a
            // map recomputed from a page that may have reloaded since.
            setRefusal({ refusal: named, vars, send, busy: false });
            return;
          }
          setRefusal(null);
          setErr(errorMessage(e));
        } finally {
          setBusy(false);
          setRefusal((r) => (r ? { ...r, busy: false } : r));
        }
      };
      return send;
    },
    [integration, teamID, reload],
  );

  // Review tier (SocialGouv/iterion#685): a three-position preset for
  // review-pr's cost/thoroughness posture, pinned per repo through the
  // integration's launch_vars (durable across re-provisioning — the same
  // generic mechanism gate_context/post_to_board already use). Only shown
  // when review-pr is actually bound here; irrelevant to every other bot.
  const [reviewTierBusy, setReviewTierBusy] = useState(false);
  const reviewTier = integration?.launch_vars?.review_tier ?? "guard";
  const setReviewTier = (tier: string) =>
    writeLaunchVars(setReviewTierBusy)({
      ...integration?.launch_vars,
      review_tier: tier,
    });

  // Merge gate: the posture of the bots that post a merge-gate commit status,
  // pinned per repo on the integration's launch_vars (`gate_enabled`), like
  // the review tier above — durable across re-provisioning. "Advisory only"
  // silences the status AND the forced re-review on every push.
  const [gateBusy, setGateBusy] = useState(false);
  const gateOn = mergeGateEnabled(integration?.launch_vars);
  const gatePinned = integration?.launch_vars?.gate_enabled !== undefined;
  const setMergeGate = (value: string) =>
    writeLaunchVars(setGateBusy)({
      ...integration?.launch_vars,
      gate_enabled: value === "off" ? "false" : "true",
    });

  const wording = forgeLabel(repo.provider);
  const status = connectionStatusMeta(repo.connection_status);
  const events = integration?.events_normalized ?? [];
  const scheduleManageHref = `/triggers?tab=schedules&repo=${encodeURIComponent(repo.repo_full_name)}`;
  const addHref = `${repoDetailPath(repo)}?${addQueryString("", {})}`;

  return (
    // <main> clips (each view owns its scroll): the page scrolls itself.
    <div className="h-full overflow-y-auto">
      <div className="mx-auto flex w-full max-w-3xl flex-col gap-4 p-4">
        <header>
          <div className="flex flex-wrap items-center gap-2">
            <h1 className="font-mono text-base font-semibold text-fg-default">
              {repo.repo_full_name}
            </h1>
            <Badge variant="neutral" size="sm">
              {repo.provider} · {wording.noun}s
            </Badge>
            {status && (
              <InlineBanner tone={status.tone} layout="inline">
                {status.label}
              </InlineBanner>
            )}
          </div>
          <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-fg-muted">
            <span>{repoSummary(listedBots.length, repoSchedules.length)}</span>
            {repo.web_url && (
              <a
                href={repo.web_url}
                target="_blank"
                rel="noreferrer"
                className="text-accent-text hover:underline"
              >
                Open on {repo.provider} ↗
              </a>
            )}
          </div>
        </header>

        {err && (
          <InlineBanner tone="danger" title="Couldn't load some repo data">
            {err}
          </InlineBanner>
        )}
        {action.error && (
          <InlineBanner tone="danger" title="Action failed">
            {action.error}
          </InlineBanner>
        )}
        {refusal && (
          <LaunchVarsRefusalBanner
            refusal={refusal.refusal}
            pins={integration?.launch_vars ?? {}}
            busy={refusal.busy}
            onEcho={() => {
              const pins = integration?.launch_vars ?? {};
              const echoed = { ...refusal.vars };
              for (const k of refusal.refusal.keys) {
                if (pins[k] !== undefined) echoed[k] = pins[k];
              }
              void refusal.send(echoed);
            }}
            onReplace={() => void refusal.send(refusal.vars, true)}
            onRetry={() => void refusal.send(refusal.vars)}
            onDismiss={() => setRefusal(null)}
          />
        )}

        <AddToRepoDrawer mode="repo-first" teamID={teamID} repoKey={forgeTeamRepoKey(repo)} />

        {integration && <section className="space-y-3 border-b border-border-subtle pb-4" aria-label="Wiring scope">
          <div className="flex flex-wrap gap-2">
            {botInScope && <Link href={botWorkspaceHref({ team: teamID, bot: selectedBot, target: integration.id, tab: "activity" })} className="rounded border border-border-control bg-surface-1 px-3 py-2 text-sm text-accent-text">Open bot workspace →</Link>}
            <Link href={wiringHref(selectedBot || undefined)} className="rounded border border-border-control bg-surface-2 px-3 py-2 text-sm">Back to bot wiring</Link>
            <label className="text-sm">Bot on this repository
              <Select aria-label="Bot on this repository" value={botParam} onChange={(e) => { navigateToBot(e.target.value); }}>
                <option value="">All bots</option>
                {botParam && !botInScope && <option value={botParam}>{botParam} · not on this installation</option>}
                {integration.bot_ids.map((id) => <option key={id} value={id}>{botLabelFor(id)}</option>)}
              </Select>
            </label>
          </div>
          <p className="text-sm"><strong>{declaredOverrides(integration)} declared override(s)</strong> · team {teamID} · connection {integration.connection_id}</p>
          <p className="text-sm text-fg-muted">Shared settings below apply to all {integration.bot_ids.length} bots on this installation: {integration.bot_ids.map(botLabelFor).join(", ")}. Selecting a bot does not narrow their scope. Other installations remain separate.</p>
          {integration.provision_pending && <InlineBanner tone="warning" layout="inline">Installation provisioning in progress.</InlineBanner>}
          {integration.subscriptions_sync_error && <InlineBanner tone="warning" layout="inline">Subscription sync failed; check automations before assuming these settings are applied.</InlineBanner>}
          {botParam && !botInScope && <InlineBanner tone="warning" layout="inline">This bot is not wired to this installation.</InlineBanner>}
        </section>}

        {/* Bots */}
        <Card flush>
          <header className="flex items-center justify-between border-b border-border-subtle px-4 py-2.5">
            <h2 className="text-xs font-semibold uppercase tracking-wider text-fg-muted">
              Bots
            </h2>
            <Link href={addHref}>
              <Button variant="primary" size="sm">
                Add bots
              </Button>
            </Link>
          </header>
          {events.length > 0 && (
            <div className="flex flex-wrap items-center gap-1.5 border-b border-border-subtle px-4 py-2 text-caption text-fg-muted">
              <span>Webhook events:</span>
              {events.map((e) => (
                <Badge key={e} variant="neutral" size="sm">
                  {e}
                </Badge>
              ))}
            </div>
          )}
          {listedBots.length === 0 ? (
            <EmptyState
              message={
                <>
                  No bot works on this repository yet. Add one so a{" "}
                  {wording.long} or an issue can put it to work.
                </>
              }
            />
          ) : (
            <ul className="divide-y divide-border-subtle">
              {listedBots.map((id) => {
                const entry = botEntryFor(id);
                return (
                  <li
                    key={id}
                    className="flex flex-wrap items-center gap-3 px-4 py-2.5"
                  >
                    <BotIdentity
                      bot={entry ?? { name: id }}
                      clampDescription
                      className="min-w-0 flex-1"
                    />
                    <div className="flex shrink-0 items-center gap-1.5">
                      <BotLaunchLink entry={entry} size="sm" />
                      {integration && <Link href={botWorkspaceHref({ team: teamID, bot: id, target: integration.id, tab: "activity" })} className="rounded border border-border-control px-3 py-1.5 text-sm text-accent-text">Workspace →</Link>}
                      <Link href={`/bots/${encodeURIComponent(id)}`}>
                        <Button variant="ghost" size="sm">
                          Open bot
                        </Button>
                      </Link>
                      {canManage && integration && (
                        <Button
                          variant="danger"
                          size="sm"
                          onClick={() => void unbind(id)}
                          disabled={action.busy}
                        >
                          Remove
                        </Button>
                      )}
                    </div>
                  </li>
                );
              })}
            </ul>
          )}
        </Card>

        <SettingsDetails title="Review and merge settings" description="Scope: entire installation">
        {/* Review tier (review-pr only) */}
        {installedBots.includes("review-pr") && (
          <Card flush>
            <header className="flex items-center justify-between border-b border-border-subtle px-4 py-2.5">
              <h2 className="text-xs font-semibold uppercase tracking-wider text-fg-muted">
                Review tier
              </h2>
            </header>
            <div className="flex flex-wrap items-center gap-3 px-4 py-2.5">
              <label htmlFor="review-tier-select" className="sr-only">
                Review tier
              </label>
              <Select
                id="review-tier-select"
                value={reviewTier}
                onChange={(e) => void setReviewTier(e.target.value)}
                disabled={!canManage || reviewTierBusy}
                className="max-w-xs"
              >
                <option value="glance">glance — frugal, cheaper model, no board</option>
                <option value="guard">guard — default posture</option>
                <option value="audit">audit — dual cross-family, low floor</option>
              </Select>
              <span className="text-caption text-fg-muted">
                Pinned on this repo&apos;s integration — survives re-provisioning.
              </span>
            </div>
          </Card>
        )}

        {/* Merge gate (a bot here posts the status, or the posture is pinned).
            The integration carries the posture: without it in hand the card
            would state one it cannot read. */}
        {integration != null && (repo.gates_merges === true || gatePinned) && (
          <Card flush>
            <header className="flex items-center justify-between border-b border-border-subtle px-4 py-2.5">
              <h2 className="text-xs font-semibold uppercase tracking-wider text-fg-muted">
                Merge gate
              </h2>
            </header>
            <div className="flex flex-wrap items-center gap-3 px-4 py-2.5">
              <label htmlFor="merge-gate-select" className="sr-only">
                Merge gate
              </label>
              <Select
                id="merge-gate-select"
                value={gateOn ? "on" : "off"}
                onChange={(e) => void setMergeGate(e.target.value)}
                disabled={!canManage || gateBusy}
                className="max-w-xs"
              >
                <option value="on">Gate merges — the bots post a merge-gate status</option>
                <option value="off">Advisory only — no merge-gate status</option>
              </Select>
              <div className="text-caption text-fg-muted">
                <div>Pinned on this repo&apos;s integration — survives re-provisioning.</div>
                <div>
                  Turning the gate off also stops forcing a re-review on every push, for every
                  bot on this repo.
                </div>
              </div>
            </div>
          </Card>
        )}

        </SettingsDetails>

        {/* Routing policy (ADR-129): the repo's binding-level routing block,
            edited through the same shared strict-JSON editor as the org and
            team levels. Present only when the repo is integrated. */}
        {integration != null && (
          <InstallationOverrides key={`${teamID}:${integration.id}:${selectedBot}`} teamID={teamID} integration={integration} bot={botInScope ? selectedBot : ""} canManage={canManage} onSaved={reload} />
        )}

        {integration && botInScope && <details key={`${integration.id}:${selectedBot}`} className="border-t border-border-subtle py-3" onToggle={(e) => setSecretsOpen(e.currentTarget.open)}>
          <summary className="cursor-pointer py-2 text-sm font-medium">Secrets and sources · {botLabelFor(selectedBot)}</summary>
          {secretsOpen && <InstallationSecrets teamID={teamID} integration={integration} bot={selectedBot} />}
        </details>}
        {integration && <ResourceAudit key={`${teamID}:${integration.id}`} teamID={teamID} target="forge_integration" targetID={integration.id} canManage={canManage} />}

        {/* Schedules */}
        <Card flush>
          <header className="flex items-center justify-between border-b border-border-subtle px-4 py-2.5">
            <h2 className="text-xs font-semibold uppercase tracking-wider text-fg-muted">
              Schedules
            </h2>
            <Link
              href={scheduleManageHref}
              className="text-micro text-accent-text hover:underline"
            >
              Manage
            </Link>
          </header>
          {schedules === null ? (
            <div className="flex items-center gap-2 px-4 py-3 text-sm text-fg-muted">
              <Spinner /> Loading schedules…
            </div>
          ) : repoSchedules.length === 0 ? (
            <EmptyState
              message={
                <>
                  No schedule targets this repository.{" "}
                  <Link
                    href={scheduleManageHref}
                    className="text-accent-text hover:underline"
                  >
                    Create one
                  </Link>{" "}
                  to run a bot on a cron.
                </>
              }
            />
          ) : (
            <ul className="divide-y divide-border-subtle">
              {repoSchedules.map((s) => (
                <li
                  key={s.id}
                  className="flex flex-wrap items-center gap-x-3 gap-y-1 px-4 py-2 text-sm"
                >
                  <span className="font-medium text-fg-default">
                    {botLabelFor(s.bot_id)}
                  </span>
                  <span className="font-mono text-caption text-fg-muted">
                    {s.cron}
                  </span>
                  {humanizeCron(s.cron) && (
                    <span className="text-caption text-fg-muted">
                      {humanizeCron(s.cron)}
                    </span>
                  )}
                  <span className="ml-auto text-caption text-fg-subtle">
                    {s.disabled ? (
                      <Badge variant="neutral" size="sm">
                        paused
                      </Badge>
                    ) : (
                      `next ${formatNextFire(s.next_fire_at)}`
                    )}
                  </span>
                </li>
              ))}
            </ul>
          )}
        </Card>

        {/* Automations */}
        <Card flush>
          <header className="flex items-center justify-between border-b border-border-subtle px-4 py-2.5">
            <h2 className="text-xs font-semibold uppercase tracking-wider text-fg-muted">
              Automations
            </h2>
            <Link
              href="/triggers"
              className="text-micro text-accent-text hover:underline"
            >
              All automations
            </Link>
          </header>
          {triggersUnavailable ? (
            <div className="px-4 py-3 text-xs text-fg-muted">
              Event triggers aren't enabled on this server — this repo is
              automated via forge webhooks and schedules.
            </div>
          ) : subs === null ? (
            <div className="flex items-center gap-2 px-4 py-3 text-sm text-fg-muted">
              <Spinner /> Loading triggers…
            </div>
          ) : repoTriggers.length === 0 ? (
            <EmptyState
              message={
                <>
                  No repo-scoped trigger yet.{" "}
                  <Link href="/triggers" className="text-accent-text hover:underline">
                    Create one
                  </Link>{" "}
                  to launch a bot on an event.
                </>
              }
            />
          ) : (
            <div className="p-3">
              <TriggerList subs={repoTriggers} onChanged={() => void reload()} />
            </div>
          )}
        </Card>

        {dialog}
      </div>
    </div>
  );
}

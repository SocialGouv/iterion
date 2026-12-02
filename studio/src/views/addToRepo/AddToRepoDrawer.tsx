import { useCallback, useEffect, useMemo, useState } from "react";
import { CheckIcon } from "@radix-ui/react-icons";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useLocation, useSearch } from "wouter";

import type { BotEntryWithSchema } from "@/api/bots";
import { invalidateBotSetup } from "@/api/botSetup";
import {
  type ForgeTeamRepo,
  enableForgeRepoBots,
  forgeTeamRepoKey,
  listForgeConnections,
  listTeamForgeRepos,
} from "@/api/forgeConnections";
import { listTeamSecrets } from "@/api/secrets";
import { Badge, Button, Drawer, InlineBanner } from "@/components/ui";
import { errorMessage } from "@/lib/errorHints";
import { isRepoCapable } from "@/lib/triggers";
import { useBotsStore } from "@/store/bots";
import BotLaunchLink from "@/views/Bots/BotLaunchLink";
import { StepIndicator } from "@/views/integrations/wizard/StepIndicator";
import { repoDetailPath } from "@/views/RepoDetail/repoKey";

import {
  ADD_STEP_ORDER,
  type AddMode,
  type AddStep,
  addQueryString,
  addStepLabel,
  parseAddQuery,
  prevAddStep,
  resolveAddStep,
} from "./model";
import { RepoReviewCard, RepoSettingsCard } from "./RepoCards";
import { BotTargetStep, RepoTargetStep } from "./TargetStep";
import { FRESH_DRAFT, type RepoEnablePlan, type RepoSettingsDraft } from "./useRepoEnablePlan";

interface Outcome {
  key: string;
  repo: ForgeTeamRepo;
  status: "enabled" | "pending" | "failed";
  error?: string;
}

/**
 * AddToRepoDrawer — the one flow that puts bots on repositories. Bot-first
 * on a bot page (pick repositories), repo-first on a repo page (pick bots);
 * then per-repo settings (cron, merge gate, label filter), the dry-run review,
 * and the outcome. Its state lives in the URL (model.ts), so it survives a
 * reload and the connect wizard can hand a new repo back to it.
 */
export default function AddToRepoDrawer({
  mode,
  teamID,
  bot,
  repoKey,
}: {
  mode: AddMode;
  teamID: string;
  /** Bot-first: the bot being added. */
  bot?: BotEntryWithSchema;
  /** Repo-first: the repository bots are added to. */
  repoKey?: string;
}) {
  const search = useSearch();
  const [location, navigate] = useLocation();
  const queryClient = useQueryClient();
  const q = parseAddQuery(search);

  const go = useCallback(
    (next: { step?: AddStep | null; repos?: string[]; bots?: string[] } | null) => {
      const qs = addQueryString(search, next);
      navigate(qs ? `${location}?${qs}` : location, { replace: true });
    },
    [search, location, navigate],
  );

  const reposQuery = useQuery({
    queryKey: ["team-forge-repos", teamID],
    queryFn: () => listTeamForgeRepos(teamID),
    enabled: q.open,
  });
  const connectionsQuery = useQuery({
    queryKey: ["forge-connections", teamID],
    queryFn: () => listForgeConnections(teamID),
    enabled: q.open,
  });
  // Team secret names for the review's missing-secret flags; an unreadable
  // list flags nothing (null), it never guesses.
  const secretsQuery = useQuery({
    queryKey: ["team-secrets", teamID],
    queryFn: () => listTeamSecrets(teamID),
    enabled: q.open,
  });
  const secretNames = secretsQuery.data ? secretsQuery.data.map((s) => s.name) : null;

  const allBots = useBotsStore((s) => s.bots);
  const fetchBots = useBotsStore((s) => s.fetch);
  useEffect(() => {
    if (q.open && allBots === null) void fetchBots();
  }, [q.open, allBots, fetchBots]);
  const repoBots = useMemo(() => (allBots ?? []).filter(isRepoCapable), [allBots]);

  const repos = reposQuery.data ?? [];
  const targetRepoKeys = mode === "bot-first" ? q.repos : repoKey ? [repoKey] : [];
  const botIDsKey = mode === "bot-first" ? (bot?.name ?? "") : q.bots.join(",");
  const botIDs = useMemo(() => (botIDsKey ? botIDsKey.split(",") : []), [botIDsKey]);
  const selection = mode === "bot-first" ? q.repos : q.bots;
  const step = resolveAddStep(q.step, selection.length > 0);
  const targetRepos = targetRepoKeys
    .map((k) => repos.find((r) => forgeTeamRepoKey(r) === k))
    .filter((r): r is ForgeTeamRepo => !!r);
  // The drawer never sends an enable for a (repo, bot) pair already wired:
  // re-enabling resets the bot's cron to the manifest default. Bot-first
  // drops the repos that already serve the bot, repo-first the bots the repo
  // already serves; what is left is what Settings, Review and Enable see.
  const addedOn = (r: ForgeTeamRepo | undefined, id: string) => !!r?.bot_ids.includes(id);
  const pendingRepos =
    mode === "bot-first" ? targetRepos.filter((r) => !addedOn(r, bot?.name ?? "")) : targetRepos;
  const alreadyRepos =
    mode === "bot-first" ? targetRepos.filter((r) => addedOn(r, bot?.name ?? "")) : [];
  // A selection key already served: bot-first, a repo key; repo-first, a bot.
  const alreadyKey = (k: string) =>
    mode === "bot-first"
      ? addedOn(
          repos.find((r) => forgeTeamRepoKey(r) === k),
          bot?.name ?? "",
        )
      : addedOn(targetRepos[0], k);
  // Enable reads the repo list only once it is settled: a list refetching
  // after the connect wizard enabled a bot may still miss it.
  const reposSettled = reposQuery.isSuccess && !reposQuery.isFetching;
  const missingKeys = reposQuery.isSuccess
    ? targetRepoKeys.filter((k) => !repos.some((r) => forgeTeamRepoKey(r) === k))
    : [];
  const servedRepo = mode === "repo-first" ? targetRepos[0] : undefined;
  const pendingBotIDsKey =
    mode === "repo-first" ? botIDs.filter((id) => !addedOn(servedRepo, id)).join(",") : botIDsKey;
  const pendingBotIDs = useMemo(
    () => (pendingBotIDsKey ? pendingBotIDsKey.split(",") : []),
    [pendingBotIDsKey],
  );
  const alreadyBotIDs = mode === "repo-first" ? botIDs.filter((id) => addedOn(servedRepo, id)) : [];
  const botEntries = useMemo(
    () =>
      pendingBotIDs
        .map((id) => (bot?.name === id ? bot : (allBots ?? []).find((b) => b.name === id)))
        .filter((b): b is BotEntryWithSchema => !!b),
    [pendingBotIDs, bot, allBots],
  );
  // Nothing left to add: every selected pair is already wired.
  const nothingLeft =
    reposSettled &&
    targetRepos.length > 0 &&
    (pendingRepos.length === 0 || pendingBotIDs.length === 0);

  const [drafts, setDrafts] = useState<Record<string, RepoSettingsDraft>>({});
  const [plans, setPlans] = useState<Record<string, RepoEnablePlan>>({});
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [outcomes, setOutcomes] = useState<Outcome[] | null>(null);

  const draftUpdater = useCallback(
    (key: string) => (update: (d: RepoSettingsDraft) => RepoSettingsDraft) =>
      setDrafts((all) => ({ ...all, [key]: update(all[key] ?? FRESH_DRAFT) })),
    [],
  );
  const reportPlan = useCallback(
    (key: string, p: RepoEnablePlan) => setPlans((all) => ({ ...all, [key]: p })),
    [],
  );

  const botLabel = bot ? bot.display_name?.trim() || bot.name : "";
  const repoLabel = targetRepos[0]?.repo_full_name ?? repoKey ?? "";
  const title =
    mode === "bot-first" ? `Add ${botLabel} to repositories` : `Add bots to ${repoLabel}`;
  const here = `${location}${search ? `?${search}` : ""}`;
  const connectHref = `/integrations/connect?returnTo=${encodeURIComponent(here)}`;
  const secretsHref = (botID: string) => `/bots/${encodeURIComponent(botID)}?step=secrets`;

  const toggle = (value: string) => {
    const next = selection.includes(value)
      ? selection.filter((v) => v !== value)
      : [...selection, value];
    go(mode === "bot-first" ? { step: "target", repos: next } : { step: "target", bots: next });
  };
  const keep = mode === "bot-first" ? { repos: q.repos } : { bots: q.bots };

  const allReady =
    reposSettled &&
    pendingRepos.length > 0 &&
    pendingBotIDs.length > 0 &&
    pendingRepos.every((r) => plans[forgeTeamRepoKey(r)]?.ready === true);

  const enableAll = async () => {
    setBusy(true);
    setError(null);
    const results: Outcome[] = [];
    for (const r of pendingRepos) {
      const key = forgeTeamRepoKey(r);
      const plan = plans[key];
      if (!plan?.ready) continue;
      const { crons, launchVars, labelAllowlist } = plan.request;
      const ids = pendingBotIDs.filter((id) => !addedOn(r, id));
      if (ids.length === 0) continue;
      try {
        const res = await enableForgeRepoBots(
          teamID,
          r.connection_id,
          r.repo_full_name,
          ids,
          crons,
          launchVars,
          labelAllowlist,
        );
        results.push({ key, repo: r, status: res.pending_approval ? "pending" : "enabled" });
      } catch (e) {
        results.push({ key, repo: r, status: "failed", error: errorMessage(e) });
      }
    }
    setBusy(false);
    void queryClient.invalidateQueries({ queryKey: ["team-forge-repos", teamID] });
    void queryClient.invalidateQueries({ queryKey: ["forge-integrations", teamID] });
    for (const id of botIDs) invalidateBotSetup(queryClient, teamID, id);
    if (results.length > 0 && results.every((o) => o.status === "failed")) {
      setError(results.map((o) => `${o.repo.repo_full_name}: ${o.error}`).join(" · "));
      return;
    }
    setOutcomes(results);
    go({ ...keep, step: "done" });
  };

  const back = prevAddStep(step);
  const footer =
    step === "done" ? null : (
      <>
        {back && (
          <Button variant="ghost" size="sm" onClick={() => go({ ...keep, step: back })}>
            ← Back
          </Button>
        )}
        {step === "target" && (
          <Button
            variant="primary"
            size="sm"
            disabled={selection.filter((k) => !alreadyKey(k)).length === 0}
            onClick={() => go({ ...keep, step: "settings" })}
          >
            Next
          </Button>
        )}
        {step === "settings" && !nothingLeft && (
          <Button
            variant="primary"
            size="sm"
            disabled={pendingRepos.length === 0 || pendingBotIDs.length === 0}
            onClick={() => go({ ...keep, step: "review" })}
          >
            Review
          </Button>
        )}
        {step === "review" && !nothingLeft && (
          <Button
            variant="primary"
            size="sm"
            onClick={() => void enableAll()}
            disabled={busy || !allReady}
            loading={busy}
          >
            {busy
              ? "Enabling…"
              : mode === "bot-first"
                ? pendingRepos.length > 1
                  ? `Enable ${botLabel} on ${pendingRepos.length} repositories`
                  : `Enable ${botLabel}`
                : `Enable ${pendingBotIDs.length} bot${pendingBotIDs.length === 1 ? "" : "s"}`}
          </Button>
        )}
      </>
    );

  const cardProps = (r: ForgeTeamRepo) => {
    const key = forgeTeamRepoKey(r);
    return {
      teamID,
      repo: r,
      connection: connectionsQuery.data?.find((c) => c.id === r.connection_id),
      bots: botEntries,
      botIDs: pendingBotIDs,
      draft: drafts[key] ?? FRESH_DRAFT,
      onDraftChange: draftUpdater(key),
      planKey: key,
      onPlan: reportPlan,
      busy,
    };
  };

  return (
    <Drawer
      open={q.open}
      onOpenChange={(open) => {
        if (!open) {
          setOutcomes(null);
          setError(null);
          go(null);
        }
      }}
      title={title}
      widthClass="max-w-2xl"
      footer={footer}
    >
      <div className="space-y-4">
        <StepIndicator
          steps={ADD_STEP_ORDER.map((s) => ({ id: s, label: addStepLabel(s, mode) }))}
          current={step}
          ariaLabel={`${title} — progress`}
        />
        {error && (
          <InlineBanner tone="danger" layout="inline">
            {error}
          </InlineBanner>
        )}
        {step !== "target" && missingKeys.length > 0 && (
          <InlineBanner tone="warning" layout="inline">
            Not connected to this team any more: {missingKeys.join(", ")}.
          </InlineBanner>
        )}

        {step === "target" &&
          (mode === "bot-first" ? (
            <RepoTargetStep
              botLabel={botLabel}
              botName={bot?.name ?? ""}
              repos={repos}
              loading={reposQuery.isPending}
              error={reposQuery.isError ? errorMessage(reposQuery.error) : null}
              onRetry={() => void reposQuery.refetch()}
              selected={q.repos}
              onToggle={toggle}
              connectHref={connectHref}
            />
          ) : (
            <BotTargetStep
              repo={targetRepos[0] ?? null}
              bots={repoBots}
              loading={allBots === null}
              selected={q.bots}
              onToggle={toggle}
            />
          ))}

        {(step === "settings" || step === "review") &&
          (alreadyRepos.length > 0 || alreadyBotIDs.length > 0) && (
            <AlreadyAdded
              mode={mode}
              botLabel={botLabel}
              repos={alreadyRepos}
              repoLabel={repoLabel}
              botIDs={alreadyBotIDs}
              nothingLeft={nothingLeft}
              onBack={() => go({ ...keep, step: "target" })}
            />
          )}

        {step === "settings" &&
          !nothingLeft &&
          pendingRepos.map((r) => <RepoSettingsCard key={forgeTeamRepoKey(r)} {...cardProps(r)} />)}

        {step === "review" &&
          !nothingLeft &&
          pendingRepos.map((r) => (
            <RepoReviewCard
              key={forgeTeamRepoKey(r)}
              {...cardProps(r)}
              secretNames={secretNames}
              secretsHref={secretsHref}
            />
          ))}

        {step === "done" && (
          <DoneStep
            mode={mode}
            botEntry={mode === "bot-first" ? (bot ?? null) : null}
            botLabel={botLabel}
            botIDs={botIDs}
            outcomes={outcomes}
            navigate={navigate}
            onAnother={() => {
              setOutcomes(null);
              go({ step: "target" });
            }}
            onRetry={(failedKeys) => {
              setOutcomes(null);
              setError(null);
              // Bot-first retries only the repositories that failed; the
              // ones enabled are not sent again.
              go(
                mode === "bot-first"
                  ? { repos: failedKeys, step: "review" }
                  : { ...keep, step: "review" },
              );
            }}
            onClose={() => {
              setOutcomes(null);
              go(null);
            }}
          />
        )}
      </div>
    </Drawer>
  );
}

/** The selected pairs already wired: listed, never re-enabled. */
function AlreadyAdded({
  mode,
  botLabel,
  repos,
  repoLabel,
  botIDs,
  nothingLeft,
  onBack,
}: {
  mode: AddMode;
  botLabel: string;
  repos: ForgeTeamRepo[];
  repoLabel: string;
  botIDs: string[];
  nothingLeft: boolean;
  onBack: () => void;
}) {
  const what =
    mode === "bot-first"
      ? `${botLabel} is already on ${repos.map((r) => r.repo_full_name).join(", ")}`
      : `${botIDs.join(", ")} ${botIDs.length === 1 ? "is" : "are"} already on ${repoLabel}`;
  return (
    <InlineBanner
      tone="info"
      layout="inline"
      title={nothingLeft ? "Already added" : undefined}
      action={
        nothingLeft ? (
          <Button variant="secondary" size="sm" onClick={onBack}>
            Choose others
          </Button>
        ) : undefined
      }
    >
      {what} — {nothingLeft ? "nothing to add" : "left out"}; its settings are changed on the
      repository page.
    </InlineBanner>
  );
}

function DoneStep({
  mode,
  botEntry,
  botLabel,
  botIDs,
  outcomes,
  navigate,
  onAnother,
  onRetry,
  onClose,
}: {
  mode: AddMode;
  botEntry: BotEntryWithSchema | null;
  botLabel: string;
  botIDs: string[];
  /** This session's results; null when the step was reached by URL or a
   *  reload, and then nothing is claimed. */
  outcomes: Outcome[] | null;
  navigate: (to: string) => void;
  onAnother: () => void;
  onRetry: (failedKeys: string[]) => void;
  onClose: () => void;
}) {
  const actions = (only?: Outcome) => (
    <div className="flex flex-wrap items-center gap-2">
      {mode === "bot-first" ? (
        <>
          <Button variant="primary" onClick={onClose}>
            Back to setup
          </Button>
          <Button variant="secondary" onClick={onAnother}>
            Add to another repo
          </Button>
          <BotLaunchLink entry={botEntry} label="Launch now" />
        </>
      ) : (
        <Button variant="primary" onClick={onClose}>
          Done
        </Button>
      )}
      {only && mode === "bot-first" && (
        <Button variant="ghost" onClick={() => navigate(repoDetailPath(only.repo))}>
          View repository
        </Button>
      )}
    </div>
  );
  if (outcomes === null) {
    return (
      <div className="space-y-4">
        <p className="text-xs text-fg-muted">
          No enable ran in this window, so there is no outcome to show. Each repository's page
          lists the bots it runs.
        </p>
        {actions()}
      </div>
    );
  }
  const rows: Outcome[] = outcomes;
  const pending = rows.filter((o) => o.status === "pending");
  const failed = rows.filter((o) => o.status === "failed");
  const what = mode === "bot-first" ? botLabel : botIDs.join(", ");
  const only = rows.length === 1 ? rows[0] : undefined;
  return (
    <div className="space-y-4">
      <header className="space-y-1">
        <h2 className="text-headline font-semibold">
          <span className="inline-flex items-center gap-2">
            <span
              aria-hidden
              className="inline-flex h-6 w-6 items-center justify-center rounded-full bg-success-soft text-success-fg"
            >
              <CheckIcon className="h-4 w-4" />
            </span>
            {pending.length === rows.length ? "Awaiting org approval" : "Added"}
          </span>
        </h2>
        <p className="text-xs text-fg-muted">
          {pending.length === rows.length
            ? `Your organization requires an org admin to approve repo provisioning. Nothing is created on the forge for ${what} until it is approved.`
            : failed.length > 0
              ? `${what} — the webhook and tokens are provisioned on each repository marked enabled.`
              : `${what} — the webhook and tokens each repository needs are provisioned.`}
        </p>
      </header>
      <ul className="space-y-1">
        {rows.map((o) => (
          <li key={o.key} className="flex flex-wrap items-center gap-2 text-xs">
            <span className="font-mono text-fg-default">{o.repo.repo_full_name}</span>
            {o.status === "enabled" && (
              <Badge variant="success" size="sm">
                enabled
              </Badge>
            )}
            {o.status === "pending" && (
              <Badge variant="warning" size="sm">
                awaiting org approval
              </Badge>
            )}
            {o.status === "failed" && (
              <Badge variant="danger" size="sm">
                failed
              </Badge>
            )}
            {o.error && <span className="text-danger">{o.error}</span>}
          </li>
        ))}
      </ul>
      {failed.length > 0 && (
        <InlineBanner
          tone="danger"
          layout="inline"
          action={
            <Button variant="secondary" size="sm" onClick={() => onRetry(failed.map((o) => o.key))}>
              Retry
            </Button>
          }
        >
          {failed.length} repositor{failed.length === 1 ? "y was" : "ies were"} not provisioned —
          retry {failed.length === 1 ? "it" : "them"}.
        </InlineBanner>
      )}
      {actions(only)}
    </div>
  );
}

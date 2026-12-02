import { errorMessage } from "@/lib/errorHints";
import { useEffect, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "wouter";

import type { BotEntryWithSchema } from "@/api/bots";
import {
  type ForgeConnection,
  type ForgeConnectionHealth,
  type ForgeRepo,
  enableForgeRepoBots,
  getForgeConnectionHealth,
  listForgeRepos,
} from "@/api/forgeConnections";
import CronField from "@/components/shared/CronField";
import { Button } from "@/components/ui/Button";
import { Checkbox } from "@/components/ui/Checkbox";
import { Input } from "@/components/ui/Input";
import { Radio } from "@/components/ui/Radio";
import { Select } from "@/components/ui/Select";
import { TagInput } from "@/components/ui/TagInput";
import { hookDeliveryAddress } from "@/lib/hookBase";
import { splitNewLabelEntries } from "@/lib/labelFilter";
import { mergeGateLabel } from "@/lib/mergeGate";
import { hasSchedule, scheduleCronFor, triggerChips } from "@/lib/triggers";
import { repoDetailPath } from "@/views/RepoDetail/repoKey";
import { ProjectBotIdentity } from "@/views/teams/tabs/integrations/ProjectBotIdentity";

import { splitBotsByOrigin } from "./model";
import {
  FRESH_DRAFT,
  type RepoEnablePlan,
  type RepoSettingsDraft,
  useRepoEnablePlan,
} from "./useRepoEnablePlan";

/**
 * RepoBotsSettings is the repo-first enable panel of one connection: search
 * and pick a repository, tick the bots, then the settings every provisioning
 * surface owes — per-bot cron, the merge-gate posture of a new repo, the
 * issue-label filter — before Enable. The connection card and the connect
 * wizard embed it; the add-to-repo drawer renders the same settings
 * (RepoSettingsFields) over the same rules (useRepoEnablePlan).
 */
export function RepoBotsSettings({
  teamID,
  conn,
  repoBots,
  preselectBot,
  onDone,
  onCancel,
  onError,
}: {
  teamID: string;
  conn: ForgeConnection;
  repoBots: BotEntryWithSchema[];
  preselectBot?: string;
  /** Called once the server accepts the enable request, with the repo that
   *  was just enabled so callers (e.g. the connect wizard) can jump to it. */
  onDone: (enabled?: { repo: string; connectionID: string; pending?: boolean }) => void;
  onCancel: () => void;
  /** Reports into the parent's error slot. The EMPTY STRING is a message of
   *  this channel too — "an attempt started, take the banner down" — so a
   *  parent must read it with `||`, never `??`. Both parents do. */
  onError: (m: string) => void;
}) {
  const [search, setSearch] = useState("");
  const [repos, setRepos] = useState<ForgeRepo[]>([]);
  const [loadingRepos, setLoadingRepos] = useState(false);
  const [repo, setRepo] = useState("");
  const [chosenBots, setSelectedBots] = useState<string[]>(preselectBot ? [preselectBot] : []);
  // The selection is what the list shows: a preselected bot the list does
  // not offer (not repo-capable, or not this team's) could be neither seen
  // nor unticked, so it is never previewed or enabled.
  const selectedBots = chosenBots.filter((n) => repoBots.some((b) => b.name === n));
  // Per-bot cron overrides for scheduled bots (bot name → cron); empty entries
  // fall back to the manifest suggested_cron server-side. The merge-gate
  // posture for a FRESH provision: "Gate merges" (the server's default —
  // nothing pinned) or "Advisory only" (gate_enabled: "false"). The
  // operator's edit of the repo's issue-label filter: null while untouched.
  const [draft, setDraft] = useState<RepoSettingsDraft>(FRESH_DRAFT);
  const [busy, setBusy] = useState(false);

  // The posture and the label filter belong to the repo they were picked for:
  // switching the Repository select starts the next one on the server's
  // default posture and on its own stored filter, which is what the radios
  // and the field then show.
  useEffect(() => {
    setDraft((d) => ({ ...d, gateOn: true, labelDraft: null }));
  }, [repo]);

  const plan = useRepoEnablePlan({
    teamID,
    conn,
    repo,
    bots: repoBots,
    selectedBots,
    draft,
  });

  // Loading the repo list reports into the tab's shared banner and, like the
  // row's "Sync now", never reaches onChanged — so nothing else takes that
  // banner down. The attempt clears it: otherwise a list that failed once
  // keeps claiming it while the repos a later search loaded are on screen.
  const loadRepos = async () => {
    onError("");
    setLoadingRepos(true);
    try {
      setRepos(await listForgeRepos(teamID, conn.id, search));
    } catch (e) {
      onError(errorMessage(e));
    } finally {
      setLoadingRepos(false);
    }
  };

  useEffect(() => {
    void loadRepos();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  // GitHub App installations only expose the repos the operator granted
  // on GitHub — an empty search here used to dead-end with no
  // explanation. The health probe surfaces the installation's live
  // scope + the GitHub settings URL where it can be widened. Probe
  // failures deliberately just hide the banner.
  const healthQuery = useQuery({
    queryKey: ["forge-connection-health", teamID, conn.id],
    queryFn: () => getForgeConnectionHealth(teamID, conn.id),
    enabled: conn.kind === "github_app",
  });
  const health = healthQuery.data ?? null;

  const toggleBot = (name: string) =>
    setSelectedBots((s) => (s.includes(name) ? s.filter((b) => b !== name) : [...s, name]));

  const enable = async () => {
    if (!repo || selectedBots.length === 0) return;
    setBusy(true);
    try {
      const { crons, launchVars, labelAllowlist } = plan.request;
      const res = await enableForgeRepoBots(
        teamID,
        conn.id,
        repo,
        selectedBots,
        crons,
        launchVars,
        labelAllowlist,
      );
      onDone({ repo, connectionID: conn.id, pending: !!res.pending_approval });
    } catch (e) {
      onError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  const { team, catalog } = splitBotsByOrigin(repoBots);

  return (
    <div className="bg-surface-0 border border-border-subtle rounded p-3 space-y-3">
      <div className="flex gap-2 items-center">
        <div className="flex-1">
          <label htmlFor="forge-repo-search" className="sr-only">
            Search repos
          </label>
          <Input
            id="forge-repo-search"
            placeholder="Search repos…"
            value={search}
            onChange={(e) => setSearch(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter") void loadRepos();
            }}
          />
        </div>
        <Button
          variant="secondary"
          size="sm"
          onClick={() => void loadRepos()}
          loading={loadingRepos}
        >
          {loadingRepos ? "…" : "Search"}
        </Button>
      </div>

      {conn.kind === "github_app" && health && (
        <div
          className={`rounded border px-2.5 py-2 text-xs ${
            !loadingRepos && repos.length === 0
              ? "border-warning/40 bg-warning-soft text-warning-fg"
              : "border-border-subtle bg-surface-1 text-fg-muted"
          }`}
        >
          The GitHub App installation
          {health.installation_account ? ` on ${health.installation_account}` : ""} covers{" "}
          {health.installation_repos?.length ?? 0} repositor
          {(health.installation_repos?.length ?? 0) === 1 ? "y" : "ies"}. A repo missing
          here must first be granted to the installation on GitHub.
          {health.manage_install_url && (
            <>
              {" "}
              <a
                href={health.manage_install_url}
                target="_blank"
                rel="noreferrer"
                className="text-accent-text underline"
              >
                Add repositories on GitHub ↗
              </a>{" "}
              then hit Search again.
            </>
          )}
        </div>
      )}

      {conn.kind === "github_app" && health && <MissingGrantLines health={health} />}

      <div>
        <label htmlFor="forge-repo-pick" className="sr-only">
          Repository
        </label>
        <Select
          id="forge-repo-pick"
          value={repo}
          onChange={(e) => setRepo(e.target.value)}
        >
          <option value="">Select a repository…</option>
          {repos.map((r) => (
            <option key={r.full_name} value={r.full_name} disabled={!r.can_admin}>
              {r.full_name}
              {r.can_admin ? "" : " (no admin access)"}
            </option>
          ))}
        </Select>
      </div>

      <div>
        <div className="text-xs uppercase tracking-wider text-fg-muted mb-1">Bots to enable</div>
        {repoBots.length === 0 ? (
          <div className="text-fg-muted text-sm">
            No repo-installable bots found (a bot needs an{" "}
            <span className="font-mono">invocations:</span> block in its manifest).
          </div>
        ) : (
          <div className="space-y-3">
            {(
              [
                ["Team bots", team],
                ["Catalog", catalog],
              ] as const
            ).map(([title, inGroup]) =>
              inGroup.length === 0 ? null : (
                <div key={title}>
                  <div className="text-caption text-fg-muted mb-1">{title}</div>
                  <ul className="space-y-2">
                    {inGroup.map((b) => (
                      <li key={b.name} className="space-y-1">
                        <div className="flex gap-2">
                          <Checkbox
                            id={`fb-${b.name}`}
                            checked={selectedBots.includes(b.name)}
                            onChange={() => toggleBot(b.name)}
                            className="mt-1"
                          />
                          <label htmlFor={`fb-${b.name}`} className="text-sm">
                            <span className="font-medium">{b.display_name || b.name}</span>{" "}
                            <span className="font-mono text-fg-muted">{b.name}</span>
                            <span className="mt-0.5 flex flex-wrap gap-1">
                              {triggerChips(b).map((c) => (
                                <span
                                  key={c}
                                  className="inline-block font-mono text-caption text-fg-muted bg-surface-1 border border-border-subtle rounded px-1"
                                >
                                  {c}
                                </span>
                              ))}
                            </span>
                          </label>
                        </div>
                        {selectedBots.includes(b.name) && hasSchedule(b) && (
                          <div className="ml-6 max-w-sm">
                            <BotCronField
                              bot={b}
                              draft={draft}
                              onDraftChange={setDraft}
                              disabled={busy}
                            />
                          </div>
                        )}
                      </li>
                    ))}
                  </ul>
                </div>
              ),
            )}
          </div>
        )}
      </div>

      <RepoSettingsFields
        plan={plan}
        conn={conn}
        repo={repo}
        draft={draft}
        onDraftChange={setDraft}
        busy={busy}
        fieldKey={conn.id}
      />

      <div className="flex items-center gap-2">
        <Button
          variant="primary"
          onClick={() => void enable()}
          // Without a fresh preview the panel names no address and offers no
          // posture: provisioning from that state would register an address,
          // and pin a posture, the operator never saw.
          disabled={busy || !plan.ready}
          loading={busy}
        >
          {busy ? "Enabling…" : "Enable"}
        </Button>
        <Button variant="ghost" onClick={onCancel}>
          Cancel
        </Button>
      </div>
    </div>
  );
}

/** One scheduled bot's cron: the operator's override, else the manifest's
 *  suggested cadence. */
export function BotCronField({
  bot,
  draft,
  onDraftChange,
  disabled,
}: {
  bot: BotEntryWithSchema;
  draft: RepoSettingsDraft;
  onDraftChange: (update: (d: RepoSettingsDraft) => RepoSettingsDraft) => void;
  disabled?: boolean;
}) {
  return (
    <>
      <span className="text-caption text-fg-muted">cron (UTC — or prefix CRON_TZ=&lt;zone&gt;)</span>
      <CronField
        value={draft.crons[bot.name] ?? scheduleCronFor(bot)}
        onChange={(v) => onDraftChange((d) => ({ ...d, crons: { ...d.crons, [bot.name]: v } }))}
        disabled={disabled}
        hideLabel
        ariaLabel={`Cron schedule for ${bot.display_name || bot.name} (5-field, UTC — or prefix CRON_TZ=<zone>)`}
      />
    </>
  );
}

/**
 * The settings of one repo's enable, below its bot selection: what the
 * selection would provision (the dry-run box), the merge-gate posture, and
 * the issue-label filter. Rendered by the connection's panel and by each repo
 * of the add-to-repo drawer, over the same plan.
 */
export function RepoSettingsFields({
  plan,
  conn,
  repo,
  draft,
  onDraftChange,
  busy,
  fieldKey,
}: {
  plan: RepoEnablePlan;
  conn: Pick<ForgeConnection, "id" | "provider">;
  repo: string;
  draft: RepoSettingsDraft;
  onDraftChange: (update: (d: RepoSettingsDraft) => RepoSettingsDraft) => void;
  busy: boolean;
  /** Unique per rendered repo: the field ids and the radio group name. */
  fieldKey: string;
}) {
  const {
    preview,
    previewError,
    announcedBase,
    hookBaseIssue,
    hasConflicts,
    existing,
    integrationsError,
    freshPreview,
  } = plan;
  const labelFilterID = `forge-label-filter-${fieldKey}`;
  const gateName = `merge-gate-${fieldKey}`;
  return (
    <>
      {(preview || previewError) && (
        <div className="bg-surface-1 border border-border-subtle rounded p-2 text-xs space-y-1">
          {previewError && (
            <div className="text-warning-fg">
              What this selection would provision could not be read ({previewError}) — Enable
              stays out until it can.
            </div>
          )}
          {preview && (
            <>
              {preview.forge_native_events.length > 0 && (
                <div>
                  <span className="text-fg-muted">Will subscribe to:</span>{" "}
                  <span className="font-mono">{preview.forge_native_events.join(", ")}</span>
                </div>
              )}
              {(preview.commands?.length ?? 0) > 0 && (
                <div>
                  <span className="text-fg-muted">Commands:</span>{" "}
                  {preview.commands?.map((c) => (
                    <span key={`${c.command}:${c.bot_id}`} className="font-mono mr-1">
                      /{c.command}
                    </span>
                  ))}
                </div>
              )}
              {(preview.identity.handle || preview.identity.project_bot) && (
                <div>
                  <span className="text-fg-muted">Will post as:</span>{" "}
                  {preview.identity.project_bot ? (
                    <ProjectBotIdentity handle={preview.identity.handle} />
                  ) : (
                    <>@{preview.identity.handle}</>
                  )}
                </div>
              )}
              {announcedBase !== undefined && (
                <div>
                  <span className="text-fg-muted">Will deliver to:</span>{" "}
                  {hookBaseIssue === null ? (
                    <span className="font-mono">
                      {hookDeliveryAddress(announcedBase, conn.provider)}
                    </span>
                  ) : (
                    // The base is empty when the deployment has no public URL,
                    // and not an absolute http(s) URL when what it has is not
                    // an address: either way the hook URL is one every forge
                    // refuses, so no address is announced.
                    <span className="text-warning-fg">
                      {hookBaseIssue}; pin a base URL on the connection above.
                    </span>
                  )}
                </div>
              )}
              {hasConflicts &&
                preview.conflicts.map((c) => (
                  <div key={c} className="text-danger">
                    ⚠ {c}
                  </div>
                ))}
            </>
          )}
        </div>
      )}

      {plan.showsPosture && existing && (
        // The posture of a repo already integrated here is pinned on its
        // integration and changed over that whole map — on the repo page,
        // which owns the write. Said here so a re-enable does not read as a
        // chance to change it.
        <div className="text-xs text-fg-muted">
          Merge gate: {mergeGateLabel(existing.launch_vars)} —{" "}
          <Link href={repoDetailPath(existing)} className="text-accent-text underline">
            change it on the repo page
          </Link>
        </div>
      )}

      {plan.postureUndecided && (
        <div className="text-xs text-fg-muted">
          Merge gate: reading this team&apos;s enabled repos…
        </div>
      )}

      {repo !== "" && integrationsError && freshPreview?.gates_merges && (
        <div className="text-xs text-warning-fg">
          Merge gate: this team&apos;s enabled repos could not be read ({integrationsError}), so
          no posture is offered — Enable keeps the stored one, or the default for a new repo.
        </div>
      )}

      {plan.offersPosture && (
        <fieldset className="space-y-1.5">
          <legend className="text-xs uppercase tracking-wider text-fg-muted">
            Merge gate
          </legend>
          <Radio
            name={gateName}
            checked={draft.gateOn}
            onChange={() => onDraftChange((d) => ({ ...d, gateOn: true }))}
            disabled={busy}
            className="items-start"
            label={
              <span className="block">
                <span className="block text-sm font-medium text-fg-default">Gate merges</span>
                <span className="block text-caption text-fg-muted">
                  The bots post a merge-gate status and re-review every push to keep it
                  current.
                </span>
              </span>
            }
          />
          <Radio
            name={gateName}
            checked={!draft.gateOn}
            onChange={() => onDraftChange((d) => ({ ...d, gateOn: false }))}
            disabled={busy}
            className="items-start"
            label={
              <span className="block">
                <span className="block text-sm font-medium text-fg-default">Advisory only</span>
                <span className="block text-caption text-fg-muted">
                  Reviews when the request opens and on demand, without a merge-gate status.
                </span>
              </span>
            }
          />
        </fieldset>
      )}

      {plan.offersLabelFilter && (
        <div>
          <label
            htmlFor={labelFilterID}
            className="block text-xs uppercase tracking-wider text-fg-muted mb-1"
          >
            Start only on these issue labels
          </label>
          <TagInput
            // The input's own uncommitted text belongs to the repo it was
            // typed for, like the list it would join.
            key={repo}
            id={labelFilterID}
            value={plan.shownLabels}
            // A text holding several labels is read as the list it is.
            onChange={(next) =>
              onDraftChange((d) => ({
                ...d,
                labelDraft: splitNewLabelEntries(plan.shownLabels, next),
              }))
            }
            placeholder="Add a label…"
            disabled={busy}
            // The cap bounds ONE committed text, which may be a whole pasted
            // list: at the widget's default of 64 a long label, or the end
            // of a pasted list, would be cut with nothing said — and a cut
            // entry never matches its label. A text past this cap still is.
            maxTagLength={4096}
          />
          <p className="mt-1 text-caption text-fg-muted">
            Separate labels with Enter or a comma. Empty = any issue label the bots declare
            starts them. Pull requests and commands are not filtered.
          </p>
          {plan.integrationsReady && plan.storedLabels.length > 0 && (
            // The list the repo holds stays named while the field is edited,
            // with what Enable does to it — clearing it widens dispatch. Named
            // from a settled read only, like every stored fact in this panel.
            <p className="mt-1 text-xs text-fg-muted">
              Label filter on this repo:{" "}
              <span className="font-mono">{plan.storedLabels.join(", ")}</span>
              {plan.labelChangeEffect}
            </p>
          )}
        </div>
      )}

      {repo !== "" && !plan.integrationsReady && !integrationsError && (
        <div className="text-xs text-fg-muted">
          Label filter: checking whether this repo already holds one…
        </div>
      )}

      {repo !== "" && integrationsError && (
        // Without a field there is nothing to send. With one — an edit made
        // before the read failed — the line says what Enable does with it.
        <div className="text-xs text-warning-fg">
          Label filter: the one this repo may hold is unknown ({integrationsError})
          {!plan.offersLabelFilter
            ? ", so none is offered — Enable keeps it."
            : plan.labelChangeEffect || " — Enable keeps it."}
        </div>
      )}
    </>
  );
}

// MissingGrantLines names each permission gap the health probe found, with
// what it costs and where it is approved — the same lines
// `iterion remote forge connections refresh` prints. Without them the API and
// the CLI were the only surfaces of a gap an operator meets as a dead panel
// or a run that fails hours in, at push time.
function MissingGrantLines({ health }: { health: ForgeConnectionHealth }) {
  const install = health.manage_install_url;
  const gaps: { key: string; text: string }[] = [];
  if (health.missing_permissions?.length) {
    gaps.push({
      key: "delivery",
      text: `Missing for app delivery (publishing the CI workflow and the image it builds): ${health.missing_permissions.join(", ")}.`,
    });
  }
  if (health.missing_ci_permissions?.length) {
    // Name every surface the gap darkens: `statuses` is also what the
    // revi/review merge-gate verdict is posted and read with, so an operator
    // told only about a card panel would not know the gate is dark too.
    const surfaces = health.missing_ci_permissions.includes("statuses")
      ? "the board card CI panel and the merge-gate verdict"
      : "the board card CI panel";
    gaps.push({
      key: "ci",
      text: `Missing for ${surfaces}: ${health.missing_ci_permissions.join(", ")}.`,
    });
  }
  if (health.missing_security_permissions?.length) {
    gaps.push({
      key: "security",
      text: `Missing for the org-wide Dependabot alerts read: ${health.missing_security_permissions.join(", ")}.`,
    });
  }
  if (gaps.length === 0) return null;
  return (
    <div className="rounded border border-warning/40 bg-warning-soft text-warning-fg px-2.5 py-2 text-xs space-y-1">
      {gaps.map((g) => (
        <div key={g.key}>{g.text}</div>
      ))}
      <div>
        An org owner approves the pending request{" "}
        {install ? (
          <a href={install} target="_blank" rel="noreferrer" className="text-accent-text underline">
            on the App&rsquo;s installation page ↗
          </a>
        ) : (
          "on the App’s installation page"
        )}
        .
      </div>
    </div>
  );
}

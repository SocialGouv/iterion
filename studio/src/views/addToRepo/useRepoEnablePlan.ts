import { useMemo } from "react";
import { keepPreviousData, useQuery } from "@tanstack/react-query";

import type { BotEntryWithSchema } from "@/api/bots";
import {
  type ForgeConnection,
  type ForgeEnablePreview,
  type ForgeIntegration,
  listForgeIntegrations,
  previewForgeEnable,
} from "@/api/forgeConnections";
import { errorMessage } from "@/lib/errorHints";
import { hookBaseProblem } from "@/lib/hookBase";
import { labelFilterChange, storedLabelFilter } from "@/lib/labelFilter";
import { hasSchedule, scheduleCronFor } from "@/lib/triggers";

/** What the operator chose for one repo: per-bot crons, the merge-gate
 *  posture, and the issue-label filter edit (null = untouched). */
export interface RepoSettingsDraft {
  crons: Record<string, string>;
  gateOn: boolean;
  labelDraft: string[] | null;
}

export const FRESH_DRAFT: RepoSettingsDraft = { crons: {}, gateOn: true, labelDraft: null };

/** The enable call's settings arguments, in enableForgeRepoBots order. */
export interface EnableRequest {
  crons: Record<string, string>;
  launchVars: Record<string, string> | undefined;
  labelAllowlist: string[] | undefined;
}

export interface RepoEnablePlan {
  integrationsReady: boolean;
  integrationsError: string | null;
  existing: ForgeIntegration | null;
  /** The preview on screen (possibly a kept one while the next loads). */
  preview: ForgeEnablePreview | null;
  previewFresh: boolean;
  freshPreview: ForgeEnablePreview | null;
  previewError: string | null;
  previewLoading: boolean;
  announcedBase: string | undefined;
  hookBaseIssue: string | null;
  hasConflicts: boolean;
  offersPosture: boolean;
  showsPosture: boolean;
  postureUndecided: boolean;
  offersLabelFilter: boolean;
  storedLabels: string[];
  shownLabels: string[];
  labelChange: string[] | undefined;
  labelChangeEffect: string;
  /** What Enable sends — derived from what is on screen, never from a choice
   *  the operator could not see. */
  request: EnableRequest;
  /** Enable may provision: a fresh preview, no conflict, a decidable posture. */
  ready: boolean;
}

/**
 * The rules one repo's enable obeys, shared by every surface that provisions
 * a repo (the connection card's panel, the connect wizard, the add-to-repo
 * drawer). Each answer is read where it is owned and only a settled one is a
 * fact: the integrations list (is this repo new here?) and the dry-run
 * preview (what would this selection provision?).
 */
export function useRepoEnablePlan({
  teamID,
  conn,
  repo,
  bots,
  selectedBots,
  draft,
}: {
  teamID: string;
  conn: Pick<ForgeConnection, "id" | "webhook_base_url">;
  repo: string;
  /** Candidate bot entries; the selected scheduled ones carry a cron. */
  bots: BotEntryWithSchema[];
  selectedBots: string[];
  draft: RepoSettingsDraft;
}): RepoEnablePlan {
  // The team's integrations, ALWAYS read here, under the Integrations tab's
  // own cache key: whether a list is fresh is a fact about the read, and only
  // its owner holds it. A list handed down as a prop is a snapshot whose
  // freshness the panel cannot check — and this cache key keeps a successful
  // snapshot next to the error of a refetch that failed, so a present list is
  // not a current one. Until the posture can be read from a settled answer,
  // none is offered: the panel could not tell a fresh repo from an integrated
  // one, and a list predating this repo's integration would offer a posture
  // the repo already pins.
  const integrationsQuery = useQuery({
    queryKey: ["forge-integrations", teamID],
    queryFn: () => listForgeIntegrations(teamID),
  });
  // Settled, hence a fact: a cache entry in error, or one being refetched, is
  // unknown however much data sits beside it.
  const integrationsReady = integrationsQuery.isSuccess && !integrationsQuery.isFetching;
  const knownIntegrations = integrationsQuery.data;
  const integrationsError = integrationsQuery.isError
    ? errorMessage(integrationsQuery.error)
    : null;

  // The integration this repo already has on this connection. Its posture is
  // pinned on launch_vars and changed on the repo page: a re-enable must not
  // restate those pins (a non-nil launch_vars is the exact desired set
  // server-side, and a partial one that would drop a pin is refused).
  const existing = useMemo(
    () =>
      (knownIntegrations ?? []).find(
        (i) => i.connection_id === conn.id && i.repo_full_name === repo,
      ) ?? null,
    [knownIntegrations, conn.id, repo],
  );

  // Fetch the authoritative preview (native events the hook will subscribe
  // to + identity + any scope/forge-block conflicts) whenever the selection
  // changes, so the operator sees exactly what Enable will provision.
  // The connection's pinned webhook base is part of the key: it decides the
  // hook_base_url the preview reports, so a pin changed elsewhere must
  // re-query rather than leave the old address on screen.
  const previewEnabled = repo !== "" && selectedBots.length > 0;
  const previewQuery = useQuery({
    queryKey: [
      "forge-enable-preview",
      teamID,
      conn.id,
      repo,
      selectedBots,
      conn.webhook_base_url ?? "",
    ],
    queryFn: () => previewForgeEnable(teamID, conn.id, repo, selectedBots),
    enabled: previewEnabled,
    // Keep the previous selection's preview on screen while the next one
    // loads, instead of blinking the box out on every checkbox toggle.
    placeholderData: keepPreviousData,
  });
  const preview = previewEnabled ? (previewQuery.data ?? null) : null;
  // Only a SETTLED answer for THIS selection describes it: a kept one belongs
  // to the previous selection (or the previous pin), and before the first one
  // lands there is no answer at all. The delivery address, the posture and
  // Enable itself therefore read a fresh answer only — the box's other lines
  // may keep the old one rather than blink out.
  const previewFresh =
    previewEnabled && previewQuery.isSuccess && !previewQuery.isPlaceholderData;
  const freshPreview = previewFresh ? preview : null;
  // A preview that failed is why Enable is out and why the box lost its
  // lines: said where the box is, rather than nowhere.
  const previewError =
    previewEnabled && previewQuery.isError ? errorMessage(previewQuery.error) : null;
  const previewLoading = previewEnabled && previewQuery.isPending;
  // What the operator must be told about the announced base, from the one
  // table both provisioning surfaces read. A server that reported no base at
  // all gave no answer about the address: nothing is said about it, where an
  // empty base IS an answer ("no public URL") and is warned about.
  const announcedBase = freshPreview?.hook_base_url;
  const hookBaseIssue = announcedBase === undefined ? null : hookBaseProblem(announcedBase);

  const hasConflicts = (preview?.conflicts?.length ?? 0) > 0;

  // The posture is a choice only for a repo integrated here for the first
  // time, once the integrations are known, and while a selected bot gates
  // merges. The choice travels only while it is on screen: an "Advisory only"
  // picked before the gating bot was unticked is not sent behind the
  // operator's back.
  const offersPosture =
    repo !== "" && integrationsReady && !existing && !!freshPreview?.gates_merges;
  const showsPosture =
    repo !== "" &&
    integrationsReady &&
    existing !== null &&
    (!!freshPreview?.gates_merges || existing.launch_vars?.gate_enabled !== undefined);
  // While a selected bot gates merges and the integrations are being read —
  // the first read, or a re-read when the window regains focus — the posture
  // cannot be decided, so Enable waits: a click then would send the default
  // posture in place of the one the operator is choosing.
  const postureUndecided =
    repo !== "" && !!freshPreview?.gates_merges && !integrationsReady && !integrationsError;

  // The issue-label filter is first offered from a settled integrations read:
  // the field shows the list the repo holds, and an empty field over a list
  // the panel has not read would invite an edit that replaces it unseen. Once
  // the operator has edited it, the field stays through later reads — an edit
  // that left the screen would either be dropped or hold Enable hostage to a
  // read that may never settle.
  const offersLabelFilter = repo !== "" && (integrationsReady || draft.labelDraft !== null);
  const storedLabels = storedLabelFilter(existing);
  const shownLabels = draft.labelDraft ?? storedLabels;
  // What Enable states about the filter: nothing while the list on screen is
  // the stored one — which an untouched field always is, on screen or not.
  const labelChange = labelFilterChange(storedLabels, shownLabels);
  // The same statement in the operator's words, said next to the stored list.
  const labelChangeEffect =
    labelChange === undefined
      ? ""
      : labelChange.length === 0
        ? " — Enable removes it."
        : " — Enable replaces it.";

  // Collect the cron for each selected scheduled bot (operator override or
  // the suggested default), so the server provisions the chosen cadence.
  const crons: Record<string, string> = {};
  for (const b of bots) {
    if (selectedBots.includes(b.name) && hasSchedule(b)) {
      const cron = (draft.crons[b.name] ?? scheduleCronFor(b)).trim();
      if (cron) crons[b.name] = cron;
    }
  }
  const request: EnableRequest = {
    crons,
    // Only a repo being integrated here for the first time carries a
    // posture pin: it has no stored launch_vars to drop, and the default
    // posture pins nothing at all.
    launchVars: offersPosture && !draft.gateOn ? { gate_enabled: "false" } : undefined,
    // The label filter travels only as a change: omitted, the server keeps
    // the list the repo holds; an empty list is its clearing form.
    labelAllowlist: labelChange,
  };

  // Without a fresh preview nothing names the address and no posture is
  // offered: provisioning from that state would register an address, and
  // pin a posture, the operator never saw.
  const ready =
    repo !== "" &&
    selectedBots.length > 0 &&
    !hasConflicts &&
    previewFresh &&
    !postureUndecided;

  return {
    integrationsReady,
    integrationsError,
    existing,
    preview,
    previewFresh,
    freshPreview,
    previewError,
    previewLoading,
    announcedBase,
    hookBaseIssue,
    hasConflicts,
    offersPosture,
    showsPosture,
    postureUndecided,
    offersLabelFilter,
    storedLabels,
    shownLabels,
    labelChange,
    labelChangeEffect,
    request,
    ready,
  };
}

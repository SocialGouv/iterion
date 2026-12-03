import { useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";

import { errorMessage } from "@/lib/errorHints";
import { formatDateTime } from "@/lib/format";
import { Button } from "@/components/ui/Button";
import { Checkbox } from "@/components/ui/Checkbox";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Input } from "@/components/ui/Input";
import { Spinner } from "@/components/ui/Spinner";
import { Table, THead, Th, TBody, Tr, Td } from "@/components/ui/Table";
import { useConfirm } from "@/hooks/useConfirm";

import {
  type OrgTeamSummary,
  type ProvisionApproval,
  type TeamCapsPatch,
  approveProvision,
  getOrgRoutingPolicy,
  getOrgSettings,
  listOrgProvisionApprovals,
  listOrgTeamSummaries,
  putOrgRoutingPolicy,
  rejectProvision,
  updateOrgSettings,
  updateOrgTeamCaps,
} from "@/api/orgGovernance";
import { type TeamUsage, fmtUSD, getOrgUsage } from "@/api/usage";
import RoutingPolicySection from "./RoutingPolicySection";
import RunPolicySection from "@/components/shared/RunPolicySection";

// GovernanceTab groups the org-admin-run controls: the ex-ante
// provisioning approval flag + its pending queue, and the per-team
// executor caps delegated from the platform console. The org-level
// monthly budget stays under Plan + quotas (super-admin managed).
export default function GovernanceTab({
  orgID,
  canManage,
}: {
  orgID: string;
  canManage: boolean;
}) {
  const queryClient = useQueryClient();
  const [err, setErr] = useState<string | null>(null);
  const { confirm, dialog } = useConfirm();

  const settingsQuery = useQuery({
    queryKey: ["org-settings", orgID],
    queryFn: () => getOrgSettings(orgID),
  });
  const approvalsQuery = useQuery({
    queryKey: ["org-provision-approvals", orgID],
    queryFn: () => listOrgProvisionApprovals(orgID),
    enabled: canManage,
  });
  const teamsQuery = useQuery({
    queryKey: ["org-team-summaries", orgID],
    queryFn: () => listOrgTeamSummaries(orgID),
  });
  // Each team's month beside its ceilings. Its failure blanks no cap: each
  // row says its consumption is unavailable, and why.
  const usageQuery = useQuery({
    queryKey: ["org-usage", orgID],
    queryFn: () => getOrgUsage(orgID),
  });

  const settings = settingsQuery.data ?? null;
  const approvals = approvalsQuery.data ?? [];
  const teams = teamsQuery.data ?? [];
  const usageErr = usageQuery.error
    ? errorMessage(usageQuery.error)
    : (usageQuery.data?.teams_error ?? null);
  const usageByTeam = new Map(
    (usageQuery.data?.team_usage ?? []).map((u) => [u.team_id, u]),
  );
  // A failed fetch must never render as an empty-but-healthy tab ("None."
  // over a queue that exists) — mutation errors win the shared banner,
  // else whichever query failed.
  const fetchErr =
    settingsQuery.error ?? approvalsQuery.error ?? teamsQuery.error ?? null;
  const banner = err ?? (fetchErr ? errorMessage(fetchErr) : null);

  const reload = () => {
    setErr(null);
    void queryClient.invalidateQueries({ queryKey: ["org-settings", orgID] });
    void queryClient.invalidateQueries({ queryKey: ["org-provision-approvals", orgID] });
    void queryClient.invalidateQueries({ queryKey: ["org-team-summaries", orgID] });
    void queryClient.invalidateQueries({ queryKey: ["org-usage", orgID] });
  };

  const toggleApprovalFlag = async (next: boolean) => {
    try {
      await updateOrgSettings(orgID, { require_provision_approval: next });
      reload();
    } catch (e) {
      setErr(errorMessage(e));
    }
  };

  const approve = async (a: ProvisionApproval) => {
    const extras = approvalExtras(a);
    const ok = await confirm({
      title: "Approve provisioning?",
      message: `Enable ${a.bot_ids.join(", ")} on ${a.repo_full_name}${extras ? ` (${extras})` : ""}? The webhook and token are created on the forge immediately.`,
      confirmLabel: "Approve",
    });
    if (!ok) return;
    try {
      await approveProvision(orgID, a.id);
      reload();
    } catch (e) {
      setErr(errorMessage(e));
    }
  };

  const reject = async (a: ProvisionApproval) => {
    const ok = await confirm({
      title: "Reject provisioning?",
      message: `Reject the request to enable ${a.bot_ids.join(", ")} on ${a.repo_full_name}? The requesting team admin can submit a new one.`,
      confirmLabel: "Reject",
      confirmVariant: "danger",
    });
    if (!ok) return;
    try {
      await rejectProvision(orgID, a.id);
      reload();
    } catch (e) {
      setErr(errorMessage(e));
    }
  };

  return (
    <div className="space-y-6">
      {dialog}
      {banner && (
        <InlineBanner tone="danger" layout="inline">
          {banner}
        </InlineBanner>
      )}

      <RoutingPolicySection
        scope="org"
        id={orgID}
        canManage={canManage}
        getPolicy={getOrgRoutingPolicy}
        putPolicy={putOrgRoutingPolicy}
      />

      <RunPolicySection level={{ scope: "org", orgID }} canManage={canManage} />

      <section className="bg-surface-1 border border-border-subtle rounded-[var(--radius-lg)] shadow-[var(--shadow-sm)] p-4 space-y-2">
        <h3 className="font-medium">Provisioning approval</h3>
        <p className="text-xs text-fg-muted">
          When on, a team admin's request to connect a repo to a bot (or add a
          bot to a connected repo) waits for an org admin's approval — nothing
          is created on the forge until approved. Org admins provision
          directly.
        </p>
        {settings === null ? (
          <Spinner size="sm" label="Loading settings" />
        ) : (
          <Checkbox
            label="Require org approval for repo provisioning"
            checked={settings.require_provision_approval}
            disabled={!canManage}
            onChange={(e) => void toggleApprovalFlag(e.target.checked)}
          />
        )}
      </section>

      {canManage && (
        <section>
          <h3 className="font-medium mb-2">Pending provisioning requests</h3>
          {approvalsQuery.error ? (
            <div className="text-fg-muted text-sm">Could not load the queue — see the error above.</div>
          ) : approvals.length === 0 ? (
            <div className="text-fg-muted text-sm">None.</div>
          ) : (
            <Table caption="Pending provisioning requests">
              <THead>
                <Th>Repository</Th>
                <Th>Bots</Th>
                <Th>Team</Th>
                <Th>Requested by</Th>
                <Th>Requested</Th>
                <Th align="right" srLabel="Actions" />
              </THead>
              <TBody>
                {approvals.map((a) => (
                  <Tr key={a.id}>
                    <Td className="font-mono text-xs">{a.repo_full_name}</Td>
                    <Td>
                      {a.bot_ids.join(", ")}
                      {approvalExtras(a) && (
                        <div className="text-caption text-fg-muted">{approvalExtras(a)}</div>
                      )}
                    </Td>
                    <Td className="font-mono text-xs">{a.tenant_id}</Td>
                    <Td className="font-mono text-xs">{a.requested_by}</Td>
                    <Td className="text-fg-muted">{formatDateTime(a.created_at)}</Td>
                    <Td align="right">
                      <div className="inline-flex gap-2">
                        <Button variant="primary" size="sm" onClick={() => void approve(a)}>
                          Approve
                        </Button>
                        <Button variant="danger" size="sm" onClick={() => void reject(a)}>
                          Reject
                        </Button>
                      </div>
                    </Td>
                  </Tr>
                ))}
              </TBody>
            </Table>
          )}
        </section>
      )}

      <section>
        <h3 className="font-medium mb-2">Per-team usage caps</h3>
        <p className="text-xs text-fg-muted mb-2">
          Limits enforced at launch, per team. For the executor caps, 0
          inherits the platform default. The monthly ceilings cap this team's
          share of the org's month, under the org's own budget (0 or -1: no
          ceiling of its own), and each shows what the team has used this
          month; the org-wide monthly budget lives under Plan + quotas and is
          managed by platform admins.
        </p>
        <Table caption="Per-team usage caps">
          <THead>
            <Th>Team</Th>
            <Th>Max concurrent runs</Th>
            <Th>Launches / min</Th>
            <Th>Runs / month</Th>
            <Th>LLM $ / month</Th>
            {canManage && <Th align="right" srLabel="Actions" />}
          </THead>
          <TBody>
            {teams.map((t) => (
              <TeamCapsRow
                key={t.id}
                orgID={orgID}
                team={t}
                used={
                  usageQuery.isPending
                    ? undefined
                    : (usageByTeam.get(t.id) ??
                      // No row and nothing failed: the server shows this
                      // caller only the teams it can view.
                      (usageErr ? { error: usageErr } : undefined))
                }
                canManage={canManage}
                onSaved={reload}
                onError={setErr}
              />
            ))}
          </TBody>
        </Table>
      </section>
    </div>
  );
}

// approvalExtras summarises the automation switches the approval would
// replay verbatim — what the admin is REALLY approving beyond the bot
// list, including the shapes that RETARGET the record: a replace request
// makes the listed bots the exact set (the dropped ones are disabled),
// and launch_vars_replace makes the spoken map the whole set of pins.
// Empty string when the request carries none.
function approvalExtras(a: ProvisionApproval): string {
  const parts: string[] = [];
  if (a.replace) {
    const kept = new Set(a.bot_ids);
    const dropped = (a.base_bot_ids ?? []).filter((b) => !kept.has(b));
    parts.push(
      dropped.length > 0
        ? `replaces the bot set — disables: ${dropped.join(", ")}`
        : "replaces the bot set (the listed bots become the exact set)",
    );
  }
  // The spoken-empty gestures. Spoken-ness has two witnesses on this wire:
  // the Set fact (records parked since the flags shipped) and the field
  // itself — null means silent, an empty-but-present value IS the gesture
  // (a legacy record parked before the flags carried the empty value and
  // no fact). Either witness renders the gesture the approval executes.
  if (a.auto_fix === true) parts.push("zero-touch auto-fix ON");
  else if (a.auto_fix === false) parts.push("zero-touch auto-fix OFF");
  const holdEmpty = (a.hold_labels ?? []).length === 0;
  if (holdEmpty && (a.hold_labels_set || a.hold_labels != null)) {
    // The whole-pause lift re-arms exactly the labels the base recorded —
    // name them when the base is on the record, the partial branch's
    // rationale: the bare claim reads as the whole story.
    const lifted = a.base_hold_labels ?? [];
    parts.push(
      "hold labels: lifts the automation pause" +
        (lifted.length > 0 ? ` — lifts: ${lifted.join(", ")}` : ""),
    );
  } else if (a.hold_labels && a.hold_labels.length > 0) {
    // A base recorded means the change acts on a stored set: name what it
    // lifts — a partial lift parks precisely because of the label it
    // removes from the pause, and the destination list alone reads as the
    // whole story. Absent base (new repo, empty stored set): nothing can
    // be lifted, so no delta claim.
    const spoken = a.hold_labels;
    const lifted = (a.base_hold_labels ?? []).filter((l) => !spoken.includes(l));
    parts.push(
      `hold labels: ${spoken.join(", ")}` +
        (lifted.length > 0 ? ` — lifts: ${lifted.join(", ")}` : ""),
    );
  }
  const allowEmpty = (a.label_allowlist ?? []).length === 0;
  if (allowEmpty && (a.label_allowlist_set || a.label_allowlist != null)) {
    // Same delta rule as the pause lift: the widen re-arms exactly the
    // stored allowlist.
    const widened = a.base_label_allowlist ?? [];
    parts.push(
      "label allowlist: widens dispatch to any label" +
        (widened.length > 0 ? ` — widens to: ${widened.join(", ")}` : ""),
    );
  } else if (a.label_allowlist && a.label_allowlist.length > 0) {
    const widened = a.label_allowlist.filter((l) => !(a.base_label_allowlist ?? []).includes(l));
    parts.push(
      `label allowlist: ${a.label_allowlist.join(", ")}` +
        (widened.length > 0 ? ` — widens to: ${widened.join(", ")}` : ""),
    );
  }
  const mapSpoken = a.launch_vars_set || a.launch_vars != null;
  const mapEmpty = Object.keys(a.launch_vars ?? {}).length === 0;
  if (mapSpoken && mapEmpty) {
    // A spoken empty map IS the whole-map clear — replace flag or not,
    // Set fact or legacy empty-but-present value.
    parts.push("launch vars: replaces the whole map — clears every existing pin");
  } else if (a.launch_vars) {
    // The map the replay applies, whatever parked the record: replace
    // makes the spoken map the whole set of pins, a legacy (flagless)
    // map applies exactly the same way.
    parts.push(
      a.launch_vars_replace
        ? `launch vars replace the whole map: ${Object.entries(a.launch_vars)
            .map(([k, v]) => `${k}=${v}`)
            .join(", ")}`
        : `launch vars: ${Object.entries(a.launch_vars)
            .map(([k, v]) => `${k}=${v}`)
            .join(", ")}`,
    );
  } else if (a.launch_vars_replace) {
    // Replace acknowledged with NO map on the wire (null or absent): the
    // server treats the record as silent and keeps the stored pins — say
    // that, not a clear.
    parts.push("launch vars: replace requested but no map spoken — the stored pins stay");
  }
  if (a.schedule_crons && Object.keys(a.schedule_crons).length > 0)
    parts.push(
      `schedules: ${Object.entries(a.schedule_crons)
        .map(([k, v]) => `${k} @ ${v}`)
        .join(", ")}`,
    );
  if (a.overlap) parts.push(`overlap: ${a.overlap}`);
  const routing = routingSummary(a);
  if (routing) parts.push(routing);
  const pool = poolSummary(a);
  if (pool) parts.push(pool);
  return parts.join(" · ");
}

// poolSummary renders the pool block a parked request speaks about (ADR-164)
// — which key pool would fund the repo's unattended runs — as one line: the
// pool, OPTED OUT when the block disables the pool for this repo, the
// strategy verbatim when the block carries one; CLEARED when the request
// wipes a stored block. "" when the request says nothing about the pool
// (pool_set absent).
function poolSummary(a: ProvisionApproval): string {
  if (!a.pool_set) return "";
  if (!a.pool) return "pool: CLEARED";
  const state = a.pool.enabled ? "" : " (OPTED OUT)";
  const strategy =
    a.pool.strategy && Object.keys(a.pool.strategy).length > 0
      ? `, ${JSON.stringify(a.pool.strategy)}`
      : "";
  return `pool: ${a.pool.pool_id}${state}${strategy}`;
}

// routingSummary renders the routing block a parked request speaks about —
// the payload this gate exists to arbitrate — as one line: the pin(s) it
// applies (selector → backend[/model][/provider], with the effort slot
// when the pin carries one) followed by every non-override cell verbatim
// (the providers allowlist, strict, pair_order, triggers, model_classes,
// cross_harness, refused_pinned_key — whatever the block carries), or
// CLEARED when the request wipes a previously approved block. "" when the
// request says nothing about routing (routing_set absent).
function routingSummary(a: ProvisionApproval): string {
  if (!a.routing_set) return "";
  if (!a.routing) return "routing: CLEARED";
  const routing = a.routing as Record<string, unknown>;
  const ov = routing.overrides;
  if (Array.isArray(ov) && ov.length > 0) {
    const pins = ov.map((o) => {
      const rec = (o ?? {}) as Record<string, unknown>;
      const sel = typeof rec.selector === "string" ? rec.selector : "?";
      const target =
        [rec.backend, rec.model, rec.provider]
          .filter((v): v is string => typeof v === "string")
          .join("/") || "?";
      const effort =
        typeof rec.effort === "string" && rec.effort !== ""
          ? ` (effort: ${rec.effort})`
          : "";
      return `${sel} → ${target}${effort}`;
    });
    const rest = { ...routing };
    delete rest.overrides;
    const extra = Object.keys(rest).length > 0 ? `, ${JSON.stringify(rest)}` : "";
    return `routing: ${pins.join(", ")}${extra}`;
  }
  return `routing: ${JSON.stringify(a.routing)}`;
}

function TeamCapsRow({
  orgID,
  team,
  used,
  canManage,
  onSaved,
  onError,
}: {
  orgID: string;
  team: OrgTeamSummary;
  // used: the team's month, an error saying why it is unknown, or
  // undefined while it loads.
  used: TeamUsage | { error: string } | undefined;
  canManage: boolean;
  onSaved: () => void;
  onError: (m: string) => void;
}) {
  const [runs, setRuns] = useState(String(team.max_concurrent_runs ?? 0));
  const [rate, setRate] = useState(String(team.launch_rate_per_min ?? 0));
  const [monthRuns, setMonthRuns] = useState(String(team.monthly_run_quota ?? 0));
  const [monthUSD, setMonthUSD] = useState(String(team.monthly_cost_cap_usd ?? 0));
  const [busy, setBusy] = useState(false);
  const dirty =
    runs !== String(team.max_concurrent_runs ?? 0) ||
    rate !== String(team.launch_rate_per_min ?? 0) ||
    monthRuns !== String(team.monthly_run_quota ?? 0) ||
    monthUSD !== String(team.monthly_cost_cap_usd ?? 0);

  const save = async () => {
    const runsN = Number(runs);
    const rateN = Number(rate);
    const monthRunsN = Number(monthRuns);
    const monthUSDN = Number(monthUSD);
    // An executor cap the operator changes is 0 (inherit) or a limit: an
    // explicit unbounded is a platform admin's to set. A stored value left
    // untouched is never re-sent, so it never blocks the row.
    const capOK = (n: number, stored: number | undefined) =>
      Number.isInteger(n) && (n >= 0 || n === (stored ?? 0));
    if (!capOK(runsN, team.max_concurrent_runs) || !capOK(rateN, team.launch_rate_per_min)) {
      onError("Executor caps must be non-negative integers (0 = platform default).");
      return;
    }
    if (!Number.isInteger(monthRunsN) || monthRunsN < -1) {
      onError("The monthly run ceiling must be an integer: -1 or 0 (none) or a limit.");
      return;
    }
    if (!Number.isFinite(monthUSDN) || (monthUSDN < 0 && monthUSDN !== -1)) {
      onError("The monthly dollar ceiling must be -1 (none), 0 (none) or an amount.");
      return;
    }
    // Submit ONLY the fields that changed: the server validates the
    // layer above the team per submitted field, so re-sending an unchanged
    // stored value (e.g. a super-admin cap above the ceiling) would get
    // this row rejected for a field the operator never touched.
    const patch: TeamCapsPatch = {};
    if (runsN !== (team.max_concurrent_runs ?? 0)) patch.max_concurrent_runs = runsN;
    if (rateN !== (team.launch_rate_per_min ?? 0)) patch.launch_rate_per_min = rateN;
    if (monthRunsN !== (team.monthly_run_quota ?? 0)) patch.monthly_run_quota = monthRunsN;
    if (monthUSDN !== (team.monthly_cost_cap_usd ?? 0)) patch.monthly_cost_cap_usd = monthUSDN;
    if (Object.keys(patch).length === 0) return;
    setBusy(true);
    try {
      await updateOrgTeamCaps(orgID, team.id, patch);
      onSaved();
    } catch (e) {
      onError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Tr>
      <Td>{team.name}</Td>
      <Td>
        {canManage ? (
          <Input
            size="sm"
            type="number"
            min={0}
            value={runs}
            onChange={(e) => setRuns(e.target.value)}
            aria-label={`Max concurrent runs for ${team.name}`}
            className="w-24"
          />
        ) : (
          capLabel(team.max_concurrent_runs)
        )}
        <OverrideLine value={team.max_concurrent_runs_override} />
      </Td>
      <Td>
        {canManage ? (
          <Input
            size="sm"
            type="number"
            min={0}
            value={rate}
            onChange={(e) => setRate(e.target.value)}
            aria-label={`Launch rate per minute for ${team.name}`}
            className="w-24"
          />
        ) : (
          capLabel(team.launch_rate_per_min)
        )}
        <OverrideLine value={team.launch_rate_per_min_override} />
      </Td>
      <Td>
        {canManage ? (
          <Input
            size="sm"
            type="number"
            min={-1}
            value={monthRuns}
            onChange={(e) => setMonthRuns(e.target.value)}
            aria-label={`Monthly run ceiling for ${team.name}`}
            className="w-24"
          />
        ) : (
          ceilingLabel(team.monthly_run_quota)
        )}
        <UsedLine used={used} pick={(u) => String(u.runs_this_month)} />
      </Td>
      <Td>
        {canManage ? (
          <Input
            size="sm"
            type="number"
            min={-1}
            step="0.01"
            value={monthUSD}
            onChange={(e) => setMonthUSD(e.target.value)}
            aria-label={`Monthly LLM cost ceiling for ${team.name}`}
            className="w-24"
          />
        ) : (
          ceilingLabel(team.monthly_cost_cap_usd)
        )}
        <UsedLine used={used} pick={(u) => fmtUSD(u.cost_usd_this_month)} />
      </Td>
      {canManage && (
        <Td align="right">
          <Button size="sm" onClick={() => void save()} disabled={!dirty || busy}>
            {busy ? <Spinner size="sm" /> : "Save"}
          </Button>
        </Td>
      )}
    </Tr>
  );
}

// OverrideLine names the platform's override of an executor cap: it, not
// the value above it, is what the gate applies to this team.
function OverrideLine({ value }: { value: number | undefined }) {
  if (value === undefined || value === 0) return null;
  return (
    <div className="text-xs text-fg-muted mt-1">
      platform override: {value < 0 ? "unbounded" : value}
    </div>
  );
}

// UsedLine is what a team has used of one monthly ceiling: the value,
// "unavailable" (with the reason on hover) when its month is unknown —
// never a zero an admin would set a ceiling against — or nothing while it
// loads.
function UsedLine({
  used,
  pick,
}: {
  used: TeamUsage | { error: string } | undefined;
  pick: (u: TeamUsage) => string;
}) {
  if (used === undefined) return null;
  const err = "error" in used ? used.error : used.usage_error;
  if (err || "error" in used) {
    return (
      <div className="text-xs text-fg-muted mt-1" title={err}>
        used: unavailable
      </div>
    );
  }
  return <div className="text-xs text-fg-muted mt-1">used: {pick(used)}</div>;
}

// capLabel reads an executor cap in the resolver's convention (ADR-175 D0):
// a positive value is the cap, -1 is explicitly unbounded, 0 inherits.
function capLabel(v: number | undefined): string | number {
  if (v === undefined || v === 0) return "default";
  return v < 0 ? "unbounded" : v;
}

// ceilingLabel reads a team's monthly ceiling: a positive value is the
// ceiling; 0 and -1 leave the team under its org's limit alone.
function ceilingLabel(v: number | undefined): string | number {
  return v !== undefined && v > 0 ? v : "org limit";
}

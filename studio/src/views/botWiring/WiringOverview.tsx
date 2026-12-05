import { useEffect } from "react";
import { useBotsStore } from "@/store/bots";
import { useQuery } from "@tanstack/react-query";
import { Link, useLocation, useSearch } from "wouter";
import { useAuth } from "@/auth/AuthContext";
import { forgeTeamRepoKey, listForgeIntegrations } from "@/api/forgeConnections";
import { listTeamSchedules } from "@/api/schedules";
import { listWebhooks } from "@/api/webhooks";
import { listTriggers } from "@/api/triggers";
import { FeatureUnavailableError } from "@/api/client";
import { Button, InlineBanner, Select } from "@/components/ui";
import { SettingsDetails } from "@/components/shared/SettingsDetails";
import { useServerInfoStore } from "@/store/serverInfo";
import { declaredOverrides, installationHref, wiringHref } from "./model";
import ResourceAudit from "./ResourceAudit";

const actionClass = "inline-block rounded border border-border-control bg-surface-2 px-3 py-2 text-sm text-fg-default hover:bg-surface-3";

export default function WiringOverview({ teamID, canManage, repoKey, onShowAll }: { teamID: string; canManage: boolean; repoKey?: string; onShowAll?: () => void }) {
  const { user } = useAuth();
  const bots = useBotsStore((s) => s.bots);
  const fetchBots = useBotsStore((s) => s.fetch);
  useEffect(() => { void fetchBots(); }, [fetchBots]);
  const botLabel = (id: string) => bots?.find((b) => b.name === id)?.display_name || id;
  const search = useSearch();
  const [, navigate] = useLocation();
  const params = new URLSearchParams(search);
  const bot = params.get("bot") ?? "";
  const byBot = params.get("axis") === "bot";
  const triggersEnabled = useServerInfoStore((s) => !!s.info?.triggers_enabled);
  const prefix = ["bot-wiring", teamID, user?.id ?? "anonymous"];
  const integrations = useQuery({ queryKey: [...prefix, "integrations"], queryFn: () => listForgeIntegrations(teamID) });
  const schedules = useQuery({ queryKey: [...prefix, "schedules"], queryFn: () => listTeamSchedules(teamID) });
  const webhooks = useQuery({ queryKey: [...prefix, "webhooks"], queryFn: () => listWebhooks(teamID) });
  const triggers = useQuery({ queryKey: [...prefix, "triggers"], queryFn: () => listTriggers(), enabled: triggersEnabled });
  // Go nil slices may arrive as null (notably connector ingress bot_ids).
  const all = (integrations.isError ? [] : integrations.data ?? []).map((i) => ({ ...i, bot_ids: i.bot_ids ?? [], events_normalized: i.events_normalized ?? [] }));
  const allSchedules = schedules.isError ? [] : schedules.data ?? [];
  const allWebhooks = (webhooks.isError ? [] : webhooks.data ?? []).map((w) => ({ ...w, bot_ids: w.bot_ids ?? [] }));
  const allTriggers = triggers.isError ? [] : triggers.data ?? [];
  const botNames = [...new Set([bot, ...all.flatMap((i) => i.bot_ids), ...allSchedules.map((s) => s.bot_id), ...allWebhooks.flatMap((w) => [...w.bot_ids, ...(w.default_bot_id ? [w.default_bot_id] : [])]), ...allTriggers.map((s) => s.bot_id)])].filter(Boolean).sort();
  const scoped = all.filter((i) => !repoKey || forgeTeamRepoKey(i) === repoKey);
  const visible = scoped.filter((i) => !bot || i.bot_ids.includes(bot));
  const scopedSchedules = allSchedules.filter((s) => !repoKey || scoped.some((i) => i.id === s.repo_integration_id));
  const scopedWebhooks = allWebhooks.filter((w) => !repoKey || scoped.some((i) => i.webhook_id === w.id));
  // Subscriptions name a repo but carry no installation identity; do not infer
  // a cross-forge link from its name alone. They remain in the team overview.
  const scopedTriggers = repoKey ? [] : allTriggers;
  const groups = byBot ? (bot ? [bot] : botNames).map((b) => ({ label: b, bot: b, rows: visible.filter((i) => i.bot_ids.includes(b)) })) : [{ label: "By repository", bot, rows: visible }];
  const refresh = () => { void integrations.refetch(); void schedules.refetch(); void webhooks.refetch(); if (triggersEnabled) void triggers.refetch(); };
  const choose = (key: string, value: string) => {
    const q = new URLSearchParams(search); q.set("tab", "wiring");
    if (value) q.set(key, value); else q.delete(key);
    navigate(`/integrations?${q}`);
  };
  const problems = [["Installations", integrations], ["Schedules", schedules], ["Webhooks", webhooks], ...(triggersEnabled ? [["Subscriptions", triggers] as const] : [])] as const;
  return <section className="space-y-6">
    <header className="space-y-2">
      <h1 className="text-lg font-semibold">Bot wiring</h1>
      <p className="text-sm text-fg-muted">Select a repository, then a bot to inspect its wiring and overrides.</p>
      <div className="flex flex-wrap items-end gap-3">
        <label className="text-sm">Group by<Select aria-label="Group bot wiring" value={byBot ? "bot" : "repo"} onChange={(e) => choose("axis", e.target.value)}><option value="repo">By repository</option><option value="bot">By bot</option></Select></label>
        <label className="text-sm">Bot<Select aria-label="Filter wiring by bot" value={bot} onChange={(e) => choose("bot", e.target.value)}><option value="">All bots</option>{botNames.map((b) => <option key={b} value={b}>{botLabel(b)}</option>)}</Select></label>
        <Button size="sm" variant="secondary" onClick={refresh}>Refresh</Button>
        <Link href="/integrations?tab=forges" className={actionClass}>Manage connections</Link>
      </div>
    </header>
    {problems.map(([label, q]) => q.isError && <InlineBanner key={label} tone="warning" layout="inline">{label} : {q.error instanceof FeatureUnavailableError ? "feature unavailable on this server" : "inventory unavailable — the list may be incomplete"}.</InlineBanner>)}
    {integrations.isPending && <p>Loading installations…</p>}
    {integrations.isSuccess && visible.length === 0 && <p>No repository installation matches this selection.</p>}
    {groups.filter((g) => g.rows.length).map((g) => <section key={g.label} className="space-y-3" aria-label={g.label}>
      {byBot && <h2 className="font-medium"><Link href={`/bots/${encodeURIComponent(g.bot)}`} className="text-accent-text underline underline-offset-2">{botLabel(g.label)}</Link></h2>}
      {g.rows.map((i) => <article key={i.id} className="border-b border-border-subtle py-4 space-y-3">
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div className="min-w-0"><h3 className="font-medium break-words">{i.repo_full_name}</h3><p className="text-xs text-fg-muted">{i.provider}</p></div>
          <Link className={actionClass} href={installationHref(i, g.bot || undefined)}>Open wiring</Link>
        </div>
        <p className="text-sm">{i.bot_ids.map(botLabel).join(" · ")} · <strong>{declaredOverrides(i)} declared override(s)</strong></p>
        <p className="text-xs text-fg-muted">Installation settings shared by {i.bot_ids.length} bot(s).</p>
        <SettingsDetails title="Technical details">
          <p className="text-xs text-fg-muted break-all">Connection {i.connection_id} · installation {i.id}</p>
          <p className="text-xs text-fg-muted">Events: {i.events_normalized.join(", ") || "no events declared"}.</p>
        </SettingsDetails>
      </article>)}
    </section>)}
    <SettingsDetails title="Related resources" description="Schedules, webhooks and subscriptions">
      <p className="text-sm text-fg-muted">These links identify each resource exactly. A repository name in a filter does not establish an installation link.</p>
      {[schedules, webhooks, ...(triggersEnabled ? [triggers] : [])].some((q) => q.isPending) && <p>Loading resources…</p>}
      {repoKey && <p className="text-sm text-fg-muted">Only resources explicitly linked to this repository installation are shown. <Button variant="ghost" size="sm" onClick={onShowAll}>View team resources</Button></p>}
      {scopedSchedules.filter((s) => !bot || s.bot_id === bot).map((s) => <div key={`schedule:${s.id}`} className="border-b border-border-subtle py-3 space-y-2">
        <p className="font-medium">{s.bot_id} · {s.disabled ? "Schedule paused" : "Schedule active"}</p>
        <p className="text-sm break-all">{s.repo_url || "No repository"} · {s.cron || `Every ${s.interval_seconds} seconds`}</p>
        <p className="text-xs text-fg-muted">{s.repo_integration_id ? `Installation ${s.repo_integration_id}` : "No explicit installation link"} · {Object.keys(s.vars ?? {}).length} declared variable(s)</p>
        <Link className={actionClass} href={`/triggers?tab=schedules&schedule=${encodeURIComponent(s.id)}`}>Manage schedule</Link>
        <ResourceAudit teamID={teamID} target="schedule" targetID={s.id} canManage={canManage} />
      </div>)}
      {scopedWebhooks.filter((w) => !bot || w.wildcard_bots || w.bot_ids.includes(bot) || w.default_bot_id === bot).map((w) => <div key={`webhook:${w.id}`} className="border-b border-border-subtle py-3 space-y-2">
        <p className="font-medium">{w.name} · Webhook {w.enabled ? "active" : "disabled"}</p>
        <p className="text-sm">{all.find((i) => i.webhook_id === w.id)?.repo_full_name ?? "No identified installation"} · {w.wildcard_bots ? "All bots allowed by this webhook" : [...new Set([...w.bot_ids, ...(w.default_bot_id ? [w.default_bot_id] : [])])].join(" · ")}</p>
        <p className="text-xs text-fg-muted">{Object.keys(w.key_overrides ?? {}).length} credential override(s) · {Object.keys(w.launch_vars ?? {}).length} variable(s). Shared by this webhook’s bots.</p>
        <Link className={actionClass} href={`/integrations?tab=webhooks&webhook=${encodeURIComponent(w.id)}`}>Manage webhook</Link>
        <ResourceAudit teamID={teamID} target="webhook" targetID={w.id} canManage={canManage} />
      </div>)}
      {!triggersEnabled && <p className="text-sm text-fg-muted">Subscriptions : feature unavailable on this server.</p>}
      {scopedTriggers.filter((s) => !bot || s.bot_id === bot).map((s) => <div key={`trigger:${s.id}`} className="border-b border-border-subtle py-3 space-y-2">
        <p className="font-medium">{s.bot_id} · {s.invocation} · {s.enabled ? "Active" : "Paused"}</p>
        <p className="text-sm">{s.repo || "No fixed repository"} · {Object.keys(s.vars ?? {}).length} variable(s) · subscription {s.id}</p>
        <Link className={actionClass} href={`/triggers?tab=automations&subscription=${encodeURIComponent(s.id)}`}>Manage subscription</Link>
        <p className="text-xs text-fg-muted">Subscription audit is not available yet.</p>
      </div>)}
    </SettingsDetails>
    {bot && <Link href={wiringHref()} onClick={onShowAll} className={actionClass}>View all team wiring</Link>}
  </section>;
}

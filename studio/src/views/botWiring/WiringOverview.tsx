import { useQuery } from "@tanstack/react-query";
import { Link, useLocation, useSearch } from "wouter";
import { useAuth } from "@/auth/AuthContext";
import { listForgeIntegrations } from "@/api/forgeConnections";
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

export default function WiringOverview({ teamID, canManage }: { teamID: string; canManage: boolean }) {
  const { user } = useAuth();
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
  const visible = all.filter((i) => !bot || i.bot_ids.includes(bot));
  const groups = byBot ? (bot ? [bot] : botNames).map((b) => ({ label: b, bot: b, rows: visible.filter((i) => i.bot_ids.includes(b)) })) : [{ label: "Par dépôt", bot, rows: visible }];
  const refresh = () => { void integrations.refetch(); void schedules.refetch(); void webhooks.refetch(); if (triggersEnabled) void triggers.refetch(); };
  const choose = (key: string, value: string) => {
    const q = new URLSearchParams(search); q.set("tab", "wiring");
    if (value) q.set(key, value); else q.delete(key);
    navigate(`/integrations?${q}`);
  };
  const problems = [["Installations", integrations], ["Planifications", schedules], ["Webhooks", webhooks], ...(triggersEnabled ? [["Abonnements", triggers] as const] : [])] as const;
  return <section className="space-y-6">
    <header className="space-y-2">
      <h1 className="text-lg font-semibold">Branchements des bots</h1>
      <p className="text-sm text-fg-muted">Choisissez un dépôt ou un bot pour comprendre ses branchements, leurs surcharges et leur portée.</p>
      <div className="flex flex-wrap items-end gap-3">
        <label className="text-sm">Lecture<Select aria-label="Lecture des branchements" value={byBot ? "bot" : "repo"} onChange={(e) => choose("axis", e.target.value)}><option value="repo">Par dépôt</option><option value="bot">Par bot</option></Select></label>
        <label className="text-sm">Bot<Select aria-label="Filtrer les branchements par bot" value={bot} onChange={(e) => choose("bot", e.target.value)}><option value="">Tous les bots</option>{botNames.map((b) => <option key={b} value={b}>{b}</option>)}</Select></label>
        <Button size="sm" variant="secondary" onClick={refresh}>Actualiser</Button>
        <Link href="/integrations?tab=forges" className={actionClass}>Gérer les connexions</Link>
      </div>
    </header>
    {problems.map(([label, q]) => q.isError && <InlineBanner key={label} tone="warning" layout="inline">{label} : {q.error instanceof FeatureUnavailableError ? "fonctionnalité indisponible sur ce serveur" : "inventaire indisponible — la liste peut être incomplète"}.</InlineBanner>)}
    {integrations.isPending && <p>Chargement des installations…</p>}
    {integrations.isSuccess && visible.length === 0 && <p>Aucune installation de dépôt pour cette sélection.</p>}
    {groups.filter((g) => g.rows.length).map((g) => <section key={g.label} className="space-y-3" aria-label={g.label}>
      {byBot && <h2 className="font-medium"><Link href={`/bots/${encodeURIComponent(g.bot)}`} className="text-accent-text underline underline-offset-2">{g.label}</Link></h2>}
      {g.rows.map((i) => <article key={i.id} className="border-b border-border-subtle py-4 space-y-3">
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div className="min-w-0"><h3 className="font-medium break-words">{i.repo_full_name}</h3><p className="text-xs text-fg-muted break-all">{i.provider} · connexion {i.connection_id} · installation {i.id}</p></div>
          <Link className={actionClass} href={installationHref(i, g.bot || undefined)}>Ouvrir le branchement</Link>
        </div>
        <p className="text-sm">{i.bot_ids.join(" · ")} · <strong>{declaredOverrides(i)} surcharge(s) déclarée(s)</strong></p>
        <p className="text-xs text-fg-muted">Réglages d’installation partagés par {i.bot_ids.length} bot(s). Déclenchements : {i.events_normalized.join(", ") || "aucun événement déclaré"}.</p>
      </article>)}
    </section>)}
    <SettingsDetails title="Autres points d’entrée et ressources liées" description="Planifications, webhooks et abonnements">
      <p className="text-sm text-fg-muted">Les liens ci-dessous conservent l’identifiant exact. Un dépôt nommé dans un filtre ne suffit pas à rattacher une ressource à une installation.</p>
      {[schedules, webhooks, ...(triggersEnabled ? [triggers] : [])].some((q) => q.isPending) && <p>Chargement des ressources…</p>}
      {allSchedules.filter((s) => !bot || s.bot_id === bot).map((s) => <div key={`schedule:${s.id}`} className="border-b border-border-subtle py-3 space-y-2">
        <p className="font-medium">{s.bot_id} · {s.disabled ? "Planification en pause" : "Planification active"}</p>
        <p className="text-sm break-all">{s.repo_url || "Sans dépôt"} · {s.cron || `Toutes les ${s.interval_seconds} secondes`}</p>
        <p className="text-xs text-fg-muted">{s.repo_integration_id ? `Installation ${s.repo_integration_id}` : "Sans rattachement explicite à une installation"} · {Object.keys(s.vars ?? {}).length} variable(s) déclarée(s)</p>
        <Link className={actionClass} href={`/triggers?tab=schedules&schedule=${encodeURIComponent(s.id)}`}>Gérer cette planification</Link>
        <ResourceAudit teamID={teamID} target="schedule" targetID={s.id} canManage={canManage} />
      </div>)}
      {allWebhooks.filter((w) => !bot || w.wildcard_bots || w.bot_ids.includes(bot) || w.default_bot_id === bot).map((w) => <div key={`webhook:${w.id}`} className="border-b border-border-subtle py-3 space-y-2">
        <p className="font-medium">{w.name} · Webhook {w.enabled ? "actif" : "désactivé"}</p>
        <p className="text-sm">{all.find((i) => i.webhook_id === w.id)?.repo_full_name ?? "Sans installation identifiée"} · {w.wildcard_bots ? "Tous les bots autorisés par ce webhook" : [...new Set([...w.bot_ids, ...(w.default_bot_id ? [w.default_bot_id] : [])])].join(" · ")}</p>
        <p className="text-xs text-fg-muted">{Object.keys(w.key_overrides ?? {}).length} surcharge(s) de credentials · {Object.keys(w.launch_vars ?? {}).length} variable(s). Portée partagée par les bots de ce webhook.</p>
        <Link className={actionClass} href={`/integrations?tab=webhooks&webhook=${encodeURIComponent(w.id)}`}>Gérer ce webhook</Link>
        <ResourceAudit teamID={teamID} target="webhook" targetID={w.id} canManage={canManage} />
      </div>)}
      {!triggersEnabled && <p className="text-sm text-fg-muted">Abonnements : fonctionnalité indisponible sur ce serveur.</p>}
      {allTriggers.filter((s) => !bot || s.bot_id === bot).map((s) => <div key={`trigger:${s.id}`} className="border-b border-border-subtle py-3 space-y-2">
        <p className="font-medium">{s.bot_id} · {s.invocation} · {s.enabled ? "Actif" : "En pause"}</p>
        <p className="text-sm">{s.repo || "Sans dépôt fixé"} · {Object.keys(s.vars ?? {}).length} variable(s) · abonnement {s.id}</p>
        <Link className={actionClass} href={`/triggers?tab=automations&subscription=${encodeURIComponent(s.id)}`}>Gérer cet abonnement</Link>
        <p className="text-xs text-fg-muted">L’audit des abonnements n’est pas encore disponible.</p>
      </div>)}
    </SettingsDetails>
    {bot && <Link href={wiringHref()} className={actionClass}>Voir tous les branchements de l’équipe</Link>}
  </section>;
}

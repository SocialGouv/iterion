import { useQuery } from "@tanstack/react-query";
import { Link, useLocation } from "wouter";
import { useAuth } from "@/auth/AuthContext";
import { getWorkspaceConfiguration, type WorkspaceInstallation, type WorkspaceRouting } from "@/api/botWorkspace";
import { Button, InlineBanner, Select } from "@/components/ui";
import { CredentialCandidate } from "@/views/account/CredentialPreview";
import ResourceAudit from "@/views/botWiring/ResourceAudit";
import { formatDateTime } from "@/lib/format";
import { botWorkspaceHref, withBotWorkspace, type BotWorkspaceContext } from "./context";

const displayValue = (value: unknown) => value === undefined ? "Not specified" : value === "" ? "Empty value" : typeof value === "string" ? value : JSON.stringify(value);
const fieldNames: Record<string, string> = { pair_order: "Credential order", providers: "Allowed providers", strict: "Strict routing", triggers: "Fallback triggers", refused_pinned_key: "Unavailable pinned key", cross_harness: "Harness switching", model_classes: "Model classes", overrides: "Model overrides" };

export default function WorkspaceConfiguration({ context, selected, configLink }: { context: BotWorkspaceContext; selected?: WorkspaceInstallation; configLink: string }) {
  const { user } = useAuth();
  const [, navigate] = useLocation();
  const source = context.source || "webhook";
  const query = useQuery({
    queryKey: ["workspace-configuration", user?.id, context.team, context.bot, context.target, source],
    queryFn: () => getWorkspaceConfiguration(context.team, context.bot, context.target, source),
    staleTime: 0,
  });
  const data = query.error ? undefined : query.data;
  const funding = data?.funding;
  const selectedKeys = funding?.candidates.filter(c => c.selected) ?? [];
  const otherKeys = funding?.candidates.filter(c => !c.selected) ?? [];
  return <section className="space-y-6">
    <div className="flex flex-wrap items-center justify-between gap-3">
      <h2 className="text-base font-medium">{selected ? "Repository configuration" : "Bot configuration"}</h2>
      <Button size="sm" variant="secondary" disabled={query.isFetching} onClick={() => void query.refetch()}>Refresh observation</Button>
    </div>
    {selected && <label className="block max-w-sm text-sm">Launch context
      <Select aria-label="Launch context" value={source} onChange={e => navigate(botWorkspaceHref({ ...context, source: e.target.value === "issue" ? "issue" : "webhook" }))}>
        <option value="webhook">Webhook · PR / command defaults</option>
        <option value="issue">Issue trigger · stored overrides</option>
      </Select>
    </label>}
    {query.isPending && <p className="text-sm text-fg-muted">Resolving configuration and funding…</p>}
    {query.error && <InlineBanner tone="warning" title="Configuration unavailable">Current settings could not be verified. Refresh to retry; an old observation is not shown as current.</InlineBanner>}
    {data && <>
      <p className="text-xs text-fg-muted">Observed {formatDateTime(data.observed_at)} · Current configuration, not a past run’s snapshot.</p>
      {data.webhook_enabled === false && <InlineBanner tone="warning" title="Webhook disabled">Funding describes what would apply if this webhook were enabled.</InlineBanner>}
      {selected && <section className="space-y-3" aria-label="Configured values">
        <h3 className="font-medium text-sm">{source === "issue" ? "Issue overrides" : "Configured launch values"}</h3>
        <p className="text-sm text-fg-muted">{source === "issue" ? "Only this bot’s issue trigger. Effective values depend on its active subscription and invocation." : "Webhook defaults, then installation overrides. Delivery inputs and workflow defaults are evaluated at launch."}</p>
        {!data.defaults_visible && <p className="text-sm text-fg-muted">Inherited source values require bot authoring access. Visible overrides retain their existing team scope.</p>}
        {data.settings.length === 0 && <p className="text-sm text-fg-muted">No visible launch declarations for this context.</p>}
        <div className="divide-y divide-border-subtle">{data.settings.map(row => <details key={row.name} className="py-3">
          <summary className="cursor-pointer text-sm">
            <span className="font-medium break-words">{row.name}</span>
            <span className="ml-3 break-all">{source === "issue" ? displayValue(row.override) : row.value === undefined ? "Not applied / unavailable" : displayValue(row.value)}</span>
            <span className="mt-1 block text-xs text-fg-muted">{row.source} · Inspect origin</span>
          </summary>
          <dl className="mt-3 space-y-2 pl-4 text-sm">
            <dt className="text-fg-muted">Inherited webhook default</dt><dd className="whitespace-pre-wrap break-all">{data.defaults_visible ? displayValue(row.inherited) : "Restricted"}</dd>
            <dt className="text-fg-muted">{source === "issue" ? "This bot’s issue override" : "Installation override · shared by its bots"}</dt><dd className="whitespace-pre-wrap break-all">{displayValue(row.override)}</dd>
          </dl>
        </details>)}</div>
      </section>}
      {data.routing && <Routing effective={data.routing} inherited={data.inherited_routing} />}
      <section className="space-y-3" aria-label="LLM funding">
        <h3 className="text-base font-medium">LLM funding</h3>
        <p className="text-sm text-fg-muted">{selected && source === "webhook" ? "Candidates for this webhook configuration. A selected slot is conditional; it is not proof of which key a run will spend." : "Funding depends on the exact launch source; repository defaults alone do not identify it."}</p>
        {data.funding_notice && <InlineBanner tone="info">{data.funding_notice}</InlineBanner>}
        {funding && <>
          {funding.refusal && <InlineBanner tone="warning" title="Funding needs attention">{funding.refusal.conditional ? "Conditional refusal: some metadata is unavailable." : "The funding preview reports a launch refusal."} {funding.refusal.reason}</InlineBanner>}
          {selectedKeys.length === 0 && <p className="text-sm">No stored credential slot selected in this observation. This alone does not establish that the launch is unfunded.</p>}
          <ul className="space-y-2">{selectedKeys.map(c => <CredentialCandidate key={c.id} candidate={c} shared={!!c.account_group && funding.candidates.filter(x => x.account_group === c.account_group).length > 1} />)}</ul>
          {otherKeys.length > 0 && <details className="py-2"><summary className="cursor-pointer text-sm">Other candidates and exclusions ({otherKeys.length})</summary><ul className="mt-3 space-y-2">{otherKeys.map(c => <CredentialCandidate key={c.id} candidate={c} shared={false} />)}</ul></details>}
          <details className="py-2"><summary className="cursor-pointer text-sm">Resolution details and limits</summary>
            <div className="mt-3 space-y-2 text-sm text-fg-muted">
              <p>Shared pool: {funding.pool.considered ? "consulted" : "not consulted"} · {funding.pool.reason}</p>
              {data.pool && <p>Pool attachment: {data.pool.pool_id || "disabled"} · {data.pool.scope_id || "No source recorded"}</p>}
              {funding.warnings.map((w, i) => <p key={i}>{w}</p>)}
            </div>
          </details>
        </>}
        <Link href={withBotWorkspace("/integrations?tab=providers", context)} className="inline-block text-sm text-accent-text underline">Open team model providers →</Link>
        <p className="text-xs text-fg-muted">Team-wide inventory. Key audiences are permissions, not proof of selection for this bot or repository.</p>
      </section>
      {data.notices.length > 0 && <details className="py-2"><summary className="cursor-pointer text-sm">Scope and interpretation</summary><div className="mt-3 space-y-2 text-sm text-fg-muted">{data.notices.map((n,i) => <p key={i}>{n}</p>)}</div></details>}
      {selected && <ResourceAudit key={`${context.team}/${selected.id}`} teamID={context.team} target="forge_integration" targetID={selected.id} canManage={data.can_manage} />}
    </>}
    <div className="space-y-3 border-t border-border-subtle pt-4 text-sm">
      <Link href={withBotWorkspace(configLink, context)} className="inline-block rounded border border-border-control px-3 py-2 text-accent-text underline underline-offset-2">{selected ? "Open installation settings" : "Open bot settings"} →</Link>
      {!selected && <div><Link href={withBotWorkspace(`/config-editor?${new URLSearchParams({ bot: context.bot })}`, context)} className="text-accent-text underline">Open editable configurations →</Link></div>}
      <p className="text-fg-muted">Existing editors enforce permissions, approval and override-removal rules. Opening settings does not change this configuration.</p>
    </div>
  </section>;
}

function Routing({ effective, inherited }: { effective: WorkspaceRouting; inherited?: WorkspaceRouting }) {
  const value = (policy: WorkspaceRouting, field: string) => policy[field] ?? (field === "strict" ? false : field === "providers" ? "No provider allowlist" : field === "model_classes" ? "Built-in model classes" : field === "overrides" ? "No override cells" : undefined);
  const summary = (v: unknown) => Array.isArray(v) ? `${v.length} ${v.length === 1 ? "entry" : "entries"}` : v && typeof v === "object" ? `${Object.keys(v).length} groups` : displayValue(v);
  const row = ([field,label]: [string,string]) => <details key={field} className="py-3 text-sm">
    <summary className="cursor-pointer"><span className="font-medium">{label}</span><span className="ml-3 break-all">{summary(value(effective,field))}</span><span className="mt-1 block text-xs text-fg-muted">From {effective.sources?.[field] || "multiple sources — inspect details"}</span></summary>
    <div className="mt-3 space-y-2 pl-4 text-fg-muted"><p className="break-all">Resolved value: {displayValue(value(effective,field))}</p><p className="break-all">Without webhook overrides: {inherited ? displayValue(value(inherited,field)) : "Unavailable"}</p>
      {Object.entries(effective.sources || {}).filter(([key]) => key.startsWith(field)).map(([key,origin]) => <p key={key} className="break-all">{key}: {origin}</p>)}
    </div>
  </details>;
  const fields = Object.entries(fieldNames).filter(([field]) => field in effective || field in (effective.sources || {}));
  const primary = new Set(["providers", "strict", "overrides"]);
  return <section className="space-y-3" aria-label="Effective routing">
    <h3 className="text-sm font-medium">Effective webhook routing</h3>
    <div className="divide-y divide-border-subtle">{fields.filter(([field]) => primary.has(field)).map(row)}</div>
    <details className="py-2"><summary className="cursor-pointer text-sm">Advanced routing</summary><div className="divide-y divide-border-subtle">{fields.filter(([field]) => !primary.has(field)).map(row)}</div></details>
  </section>;
}

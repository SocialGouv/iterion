import { useEffect, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link, useLocation, useParams, useSearch } from "wouter";
import { useAuth } from "@/auth/AuthContext";
import { getBotWorkspace, type BotWorkspace } from "@/api/botWorkspace";
import { Badge, Button, EmptyState, InlineBanner, Select, Spinner } from "@/components/ui";
import { STATUS_VARIANT, labelForStatus } from "@/components/Runs/runStatusMeta";
import { useBotsStore } from "@/store/bots";
import { errorMessage } from "@/lib/errorHints";
import { formatRelative } from "@/lib/format";
import { EXPECTED_BIRTH_PARAM, expectedBirthWire, navigationBirthState } from "@/lib/lostRuns";
import { installationHref } from "@/views/botWiring/model";
import { botWorkspaceHref, withBotWorkspace, workspaceTab, type BotWorkspaceContext, type WorkspaceTab } from "./context";

export default function BotWorkspaceView() {
  const { name = "" } = useParams<{ name: string }>();
  const q = new URLSearchParams(useSearch());
  const { activeTeamID, user } = useAuth();
  const team = q.get("team") || activeTeamID || "";
  const context: BotWorkspaceContext = { team, bot: decodeURIComponent(name), target: q.get("target") || "all", tab: workspaceTab(q.get("tab")) };
  if (!team || team !== activeTeamID) return <div className="p-4"><InlineBanner tone="warning" title="Select the workspace team">This link belongs to a different team. Switch to that team to continue; the context will not be reassigned.</InlineBanner></div>;
  return <Workspace key={JSON.stringify([user?.id, team, context.bot, context.target])} context={context} />;
}

function Workspace({ context }: { context: BotWorkspaceContext }) {
  const { user, activeTeam } = useAuth();
  const [, navigate] = useLocation();
  const [limit, setLimit] = useState(20);
  const bots = useBotsStore(s => s.bots);
  const fetchBots = useBotsStore(s => s.fetch);
  useEffect(() => { if (!bots) void fetchBots(); }, [bots, fetchBots]);
  const label = bots?.find(b => b.name === context.bot)?.display_name || context.bot;
  const query = useQuery({
    queryKey: ["bot-workspace", user?.id, context.team, context.bot, context.target, limit],
    queryFn: () => getBotWorkspace(context.team, context.bot, context.target, limit),
    refetchInterval: 30_000,
    refetchIntervalInBackground: false,
  });
  const data = query.data;
  const selected = data?.installations.find(i => i.id === context.target);
  const tabLink = (tab: WorkspaceTab) => botWorkspaceHref({ ...context, tab });
  const configLink = selected
    ? installationHref({ id: selected.id, connection_id: selected.connection_id, repo_full_name: selected.repository }, context.bot)
    : `/bots/${encodeURIComponent(context.bot)}`;

  return <div className="h-full overflow-y-auto"><div className="mx-auto flex max-w-4xl flex-col gap-5 p-4 sm:p-6">
    <header className="space-y-3">
      <div className="text-sm text-fg-muted">{activeTeam?.team_name || context.team} / Bot workspace</div>
      <h1 className="text-xl font-semibold">{label}</h1>
      {data && <label className="block text-sm">Working context
        <Select aria-label="Working context" value={context.target} onChange={e => navigate(botWorkspaceHref({ ...context, target: e.target.value }))}>
          <option value="all">All contexts · this bot</option>
          <option value="none">No repository</option>
          {data.installations.map(i => <option key={i.id} value={i.id}>{i.repository} · {i.provider} · {i.connection_id}</option>)}
        </Select>
      </label>}
      {selected && <p className="text-sm text-fg-muted">{selected.repository} · {selected.provider}</p>}
      {context.target === "none" && <p className="text-sm text-fg-muted">No repository installation is attached. A technical repository may still store configuration or state.</p>}
    </header>
    <nav aria-label="Bot workspace" className="flex gap-5 border-b border-border-subtle">
      {(["activity", "runs", "configuration"] as const).map(tab => <Link key={tab} href={tabLink(tab)} aria-current={context.tab === tab ? "page" : undefined} className={`border-b-2 py-2 text-sm ${context.tab === tab ? "border-accent text-fg-default" : "border-transparent text-fg-muted"}`}>{tab === "activity" ? "Activity" : tab === "runs" ? "Runs" : "Configuration"}</Link>)}
    </nav>
    {query.isLoading && <div className="flex items-center gap-2 text-sm"><Spinner /> Loading workspace…</div>}
    {query.error && <InlineBanner tone="danger" title="Workspace unavailable">{errorMessage(query.error)} <Button size="sm" variant="secondary" onClick={() => void query.refetch()}>Retry</Button></InlineBanner>}
    {/* A failed revalidation cannot keep presenting a removed installation as current. */}
    {data && !query.error && (context.tab === "configuration" ? <section className="space-y-4">
      <h2 className="text-base font-medium">{selected ? "Repository configuration" : "Bot configuration"}</h2>
      <p className="text-sm text-fg-muted">{selected ? "Shared installation settings and bot-specific overrides keep their existing permissions and scope." : "Bot-wide settings apply across contexts. Editable content uses its existing configuration permissions."}</p>
      <Link href={withBotWorkspace(configLink, context)} className="inline-block rounded border border-border-control px-3 py-2 text-sm text-accent-text underline underline-offset-2">{selected ? "Open installation settings" : "Open bot settings"} →</Link>
      {!selected && <div><Link href={withBotWorkspace(`/config-editor?${new URLSearchParams({ bot: context.bot })}`, context)} className="text-sm text-accent-text underline">Open editable configurations →</Link></div>}
    </section> : <WorkspaceRuns data={data} context={context} onMore={() => setLimit(n => n + 20)} />)}
  </div></div>;
}

function WorkspaceRuns({ data, context, onMore }: { data: BotWorkspace; context: BotWorkspaceContext; onMore: () => void }) {
  const visible = context.tab === "activity" ? data.runs.slice(0, 5) : data.runs;
  return <section className="space-y-3">
    <h2 className="text-base font-medium">{context.tab === "activity" ? "Recent activity" : "Related runs"}</h2>
    <p className="text-sm text-fg-muted">{context.target === "all" ? "This bot across its contexts." : context.target === "none" ? "Schedules launched without a repository installation." : "Runs attributed to this installation's webhook or schedules."}</p>
    {visible.length === 0 ? <EmptyState title="No attributed runs yet" message="There may be older activity without enough source information to attach it to this context." /> : <ul className="divide-y divide-border-subtle">
      {visible.map(run => <li key={run.id}><Link href={withBotWorkspace(`/runs/${encodeURIComponent(run.id)}${typeof run.birth_id === "string" ? `?${new URLSearchParams({ [EXPECTED_BIRTH_PARAM]: expectedBirthWire(run.birth_id) })}` : ""}`, context)} state={navigationBirthState(run.id, run.birth_id)} className="flex flex-wrap items-center gap-3 rounded py-3 hover:bg-surface-1">
        <Badge variant={STATUS_VARIANT[run.status] ?? "neutral"}>{labelForStatus(run.status)}</Badge>
        <span className="min-w-0 flex-1 break-words text-sm">{run.name || run.workflow_name}</span>
        <span className="text-xs text-fg-muted">{formatRelative(run.created_at)}</span><span className="text-sm text-accent-text">Open →</span>
      </Link></li>)}
    </ul>}
    {context.tab === "activity" && <Link href={botWorkspaceHref({ ...context, tab: "runs" })} className="inline-block text-sm text-accent-text underline">All related runs →</Link>}
    {context.tab === "runs" && data.has_more && <Button variant="secondary" onClick={onMore}>Show more runs</Button>}
    {context.target !== "all" && <p className="text-sm text-fg-muted">Older runs may lack a recorded repository binding. <Link href={botWorkspaceHref({ ...context, target: "all" })} className="text-accent-text underline">View all contexts →</Link></p>}
    <details className="border-t border-border-subtle py-3 text-sm"><summary className="cursor-pointer text-fg-muted">About this history</summary><p className="mt-2 text-fg-muted">{data.history_notice}</p></details>
  </section>;
}

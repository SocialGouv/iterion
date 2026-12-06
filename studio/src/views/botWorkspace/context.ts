export type WorkspaceTab = "activity" | "runs" | "configuration";
export interface BotWorkspaceContext {
  team: string;
  bot: string;
  /** all | none | exact installation ID; never a repository display name. */
  target: string;
  tab: WorkspaceTab;
  source?: string;
}

export function workspaceTab(value: string | null): WorkspaceTab {
  return value === "runs" || value === "configuration" ? value : "activity";
}

export function botWorkspaceHref(context: BotWorkspaceContext): string {
  return `/bots/${encodeURIComponent(context.bot)}/workspace?${new URLSearchParams({ team: context.team, target: context.target, tab: context.tab, ...(context.source ? { source: context.source } : {}) })}`;
}

/** Typed context only, never an arbitrary return URL or a second global selection. */
export function withBotWorkspace(href: string, context: BotWorkspaceContext): string {
  const [path, search = ""] = href.split("?");
  const q = new URLSearchParams(search);
  q.set("workspace_team", context.team);
  q.set("workspace_bot", context.bot);
  q.set("workspace_target", context.target);
  q.set("workspace_tab", context.tab);
  if (context.source) q.set("workspace_source", context.source);
  return `${path}?${q}`;
}

export function workspaceFromSearch(search: string): BotWorkspaceContext | null {
  const q = new URLSearchParams(search);
  const team = q.get("workspace_team"), bot = q.get("workspace_bot"), target = q.get("workspace_target");
  if (!team || !bot || !target) return null;
  return { team, bot, target, tab: workspaceTab(q.get("workspace_tab")), ...(q.get("workspace_source") ? { source: q.get("workspace_source")! } : {}) };
}

/** These routes own their context in the URL. A global repo filter alongside
 * them would suggest that it changes this workspace or its satellite. */
export function workspaceOwnsContext(path: string, search: string): boolean {
  // Match Wouter's case-insensitive route grammar, without rewriting the URL.
  path = path.replace(/\/$/, "").toLowerCase();
  if (/^\/bots\/[^/]+\/workspace\/?$/.test(path)) return true;
  if (path === "/bots/new") return false;
  const satellite = /^\/(?:bots|runs|repos)\/[^/]+\/?$/.test(path) || path === "/config-editor" || path === "/integrations";
  return satellite && workspaceFromSearch(search) !== null;
}

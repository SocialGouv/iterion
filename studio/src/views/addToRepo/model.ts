import type { BotEntryWithSchema } from "@/api/bots";
import type { ForgeEnablePreview } from "@/api/forgeConnections";
import { isLocalPath } from "@/auth/returnTo";
import { encodeRepoKey } from "@/views/RepoDetail/repoKey";

// Pure model of the add-to-repo flow — the one way a bot lands on a repo.
// Two entries open the same drawer: a bot page (bot-first: pick repositories)
// and a repo page (repo-first: pick bots). The drawer state is the URL:
// ?add=1 opens it, ?addStep= is the step, ?repos= / ?bots= carry the
// selection (comma-separated), so a deep link reopens exactly where it was.
// Kept free of React so the transitions stay unit-testable.

export type AddMode = "bot-first" | "repo-first";

export type AddStep = "target" | "settings" | "review" | "done";

export const ADD_STEP_ORDER: AddStep[] = ["target", "settings", "review", "done"];

export function addStepLabel(step: AddStep, mode: AddMode): string {
  switch (step) {
    case "target":
      return mode === "bot-first" ? "Repos" : "Bots";
    case "settings":
      return "Settings";
    case "review":
      return "Review";
    case "done":
      return "Done";
  }
}

/** The query keys the flow owns; every other key of the page is left alone. */
const OWN_KEYS = ["add", "addStep", "repos", "bots"] as const;

export interface AddQuery {
  open: boolean;
  /** Raw ?addStep= (may be absent or garbage — resolveAddStep decides). */
  step: string | null;
  /** Selected repo keys (forgeTeamRepoKey). */
  repos: string[];
  /** Selected bot names. */
  bots: string[];
}

function csv(raw: string | null): string[] {
  const out: string[] = [];
  for (const part of (raw ?? "").split(",")) {
    const v = part.trim();
    if (v && !out.includes(v)) out.push(v);
  }
  return out;
}

export function parseAddQuery(search: string | URLSearchParams): AddQuery {
  const q = typeof search === "string" ? new URLSearchParams(search) : search;
  return {
    open: q.get("add") === "1",
    step: q.get("addStep"),
    repos: csv(q.get("repos")),
    bots: csv(q.get("bots")),
  };
}

/**
 * The page's query string with the flow's keys replaced: `next` null closes
 * the flow (its keys removed), otherwise the given state is written. Keys the
 * flow does not own (?step= of the setup checklist, filters, …) survive.
 */
export function addQueryString(
  search: string | URLSearchParams,
  next: { step?: AddStep | null; repos?: string[]; bots?: string[] } | null,
): string {
  const q = new URLSearchParams(typeof search === "string" ? search : search.toString());
  for (const k of OWN_KEYS) q.delete(k);
  if (next) {
    q.set("add", "1");
    if (next.step) q.set("addStep", next.step);
    if (next.repos && next.repos.length > 0) q.set("repos", next.repos.join(","));
    if (next.bots && next.bots.length > 0) q.set("bots", next.bots.join(","));
  }
  return q.toString();
}

/** The link that opens the flow: on the bot page (bot-first) when a bot is
 *  named, else on the repo page (repo-first). */
export function addToRepoHref(opts: {
  bot?: string;
  repoKey?: string;
  repos?: string[];
  bots?: string[];
}): string {
  if (opts.bot) {
    const qs = addQueryString("", { repos: opts.repos ?? [] });
    return `/bots/${encodeURIComponent(opts.bot)}?${qs}`;
  }
  if (opts.repoKey) {
    const qs = addQueryString("", { bots: opts.bots ?? [] });
    return `/repos/${encodeRepoKey(opts.repoKey)}?${qs}`;
  }
  return "/bots";
}

/** The first step whose input is still missing: a prefilled selection never
 *  shows its picker. */
export function firstIncompleteAddStep(hasTarget: boolean): AddStep {
  return hasTarget ? "settings" : "target";
}

/**
 * The active step from the URL. An explicit valid ?addStep= wins, but a
 * forward step with nothing selected (hand-mangled URL, stale link) degrades
 * to the picker instead of rendering an empty settings or review screen.
 */
export function resolveAddStep(step: string | null | undefined, hasTarget: boolean): AddStep {
  const s = (step ?? "") as AddStep;
  if (!ADD_STEP_ORDER.includes(s)) return firstIncompleteAddStep(hasTarget);
  if (s !== "target" && !hasTarget) return "target";
  return s;
}

/** The step Back targets; null = nothing to go back to (hide the button). */
export function prevAddStep(step: AddStep): AddStep | null {
  switch (step) {
    case "settings":
      return "target";
    case "review":
      return "settings";
    default:
      return null;
  }
}

/**
 * Only accept an in-app path as returnTo — "/x…", never a URL that leaves the
 * origin once a browser normalizes it (isLocalPath: "//host", "/\host", a
 * scheme). A return target becomes a link's href, where any of those is an
 * open redirect. Null = no return.
 */
export function sanitizeReturnTo(raw: string | null | undefined): string | null {
  const v = (raw ?? "").trim();
  return isLocalPath(v) ? v : null;
}

/** A returnTo with `repos=<key>` added to its selection — how the connect
 *  wizard hands the repo it just connected back to the flow that sent it. */
export function appendRepoToReturn(returnTo: string, repoKey: string): string {
  const hashAt = returnTo.indexOf("#");
  const hash = hashAt === -1 ? "" : returnTo.slice(hashAt);
  const noHash = hashAt === -1 ? returnTo : returnTo.slice(0, hashAt);
  const qAt = noHash.indexOf("?");
  const path = qAt === -1 ? noHash : noHash.slice(0, qAt);
  const q = new URLSearchParams(qAt === -1 ? "" : noHash.slice(qAt + 1));
  const repos = csv(q.get("repos"));
  if (repoKey && !repos.includes(repoKey)) repos.push(repoKey);
  if (repos.length > 0) q.set("repos", repos.join(","));
  const qs = q.toString();
  return `${path}${qs ? `?${qs}` : ""}${hash}`;
}

/** The bot a returnTo comes back to (`/bots/<name>…`), or null — the connect
 *  wizard preselects it. */
export function botOfReturnTo(returnTo: string | null | undefined): string | null {
  const m = /^\/bots\/([^/?#]+)/.exec(returnTo ?? "");
  if (!m?.[1]) return null;
  try {
    const name = decodeURIComponent(m[1]);
    return name === "new" ? null : name;
  } catch {
    return null;
  }
}

/**
 * Where the retired /integrations/bind wizard sends a link: a named bot opens
 * its page's flow (with the repo, when one was named), else a named repo opens
 * the repo page's flow, else the Bots list.
 */
export function bindRedirectTarget(search: string): string {
  const q = new URLSearchParams(search);
  const bot = (q.get("bot") ?? "").trim();
  const repo = (q.get("repo") ?? "").trim();
  if (bot) return addToRepoHref({ bot, repos: repo ? [repo] : [] });
  if (repo) return addToRepoHref({ repoKey: repo });
  return "/bots";
}

/** /integrations?…&bot=X (the old "connect this bot to a repo" deep link)
 *  now opens the bot's own flow; null when the link names no bot. */
export function integrationsBotRedirect(search: string): string | null {
  const bot = (new URLSearchParams(search).get("bot") ?? "").trim();
  return bot ? addToRepoHref({ bot }) : null;
}

/** Splits bots the way every bot picker lists them: the team's own bots
 *  first, then the catalog (baked and platform bots). */
export function splitBotsByOrigin(bots: BotEntryWithSchema[]): {
  team: BotEntryWithSchema[];
  catalog: BotEntryWithSchema[];
} {
  return {
    team: bots.filter((b) => b.origin === "tenant"),
    catalog: bots.filter((b) => b.origin !== "tenant"),
  };
}

/* ------------------------- preview view-model ------------------------ */

export interface EnablePreviewModel {
  /** Forge-native event names the hook will subscribe to (falls back to
   *  the normalized names when the server didn't send native ones). */
  events: string[];
  /** Required token scopes: scope → why it's needed. */
  scopes: Array<{ scope: string; reason: string }>;
  /** Slash-commands the bots add to the webhook. */
  commands: Array<{ command: string; botId: string }>;
  /** Secret bindings the bots need; `missing` when the team has no secret
   *  by that name (never flagged when the secret list is unknown). */
  secrets: Array<{ botId: string; secret: string; missing: boolean }>;
  hasMissingSecrets: boolean;
  /** Who the bots post as; `projectBot` = a per-repository bot iterion mints
   *  at enable, whose `handle` is empty until the first enable. */
  identity: { handle: string; provider: string; baseUrl: string; projectBot: boolean } | null;
  /** The base the hook URL will be built from (the connection's pin, else the
   *  deployment's public URL), as the server reported it: the empty string is
   *  an answer — no public URL — and null means the server reported none. */
  hookBaseUrl: string | null;
  conflicts: string[];
  hasConflicts: boolean;
}

/**
 * Normalize the dry-run response into what the review step renders.
 * Every field degrades gracefully when absent (older servers).
 * `knownSecretNames` null = the secret list couldn't be read — don't
 * flag anything as missing on unknown data.
 */
export function buildEnablePreviewModel(
  preview: ForgeEnablePreview | null | undefined,
  knownSecretNames: string[] | null,
): EnablePreviewModel | null {
  if (!preview) return null;
  const native = preview.forge_native_events ?? [];
  const events = native.length > 0 ? native : (preview.events_normalized ?? []);
  const scopes = Object.entries(preview.scopes ?? {}).map(([scope, reason]) => ({
    scope,
    reason: reason ?? "",
  }));
  scopes.sort((a, b) => a.scope.localeCompare(b.scope));
  const commands = (preview.commands ?? []).map((c) => ({
    command: c.command,
    botId: c.bot_id,
  }));
  const secrets = (preview.secrets ?? []).map((s) => ({
    botId: s.bot_id,
    secret: s.secret,
    missing: knownSecretNames !== null && !knownSecretNames.includes(s.secret),
  }));
  const identity =
    preview.identity?.handle || preview.identity?.project_bot
      ? {
          handle: preview.identity.handle ?? "",
          provider: preview.identity.provider ?? "",
          baseUrl: preview.identity.base_url ?? "",
          projectBot: preview.identity.project_bot === true,
        }
      : null;
  const conflicts = preview.conflicts ?? [];
  return {
    events,
    scopes,
    commands,
    secrets,
    hasMissingSecrets: secrets.some((s) => s.missing),
    identity,
    hookBaseUrl: preview.hook_base_url ?? null,
    conflicts,
    hasConflicts: conflicts.length > 0,
  };
}

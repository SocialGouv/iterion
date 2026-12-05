// Bot setup read model — GET /api/teams/{id}/bots/{bot_id}/setup and
// GET /api/teams/{id}/bots/setup-summary. A view the server folds over the
// stores a bot's wiring lives in (source, repositories, triggers, secrets,
// funding, first run); never a second source of truth. The shapes are the
// generated schema's; the step states and the origin, plain strings there,
// are narrowed here at the boundary.

import type { QueryClient } from "@tanstack/react-query";

import { request } from "./client";
import type { components } from "./schema";

type Schemas = components["schemas"];

/** A step's verdict. Rank: n/a = ok < attention < unknown < missing. */
export type SetupState = "ok" | "attention" | "missing" | "unknown" | "n/a";

const SETUP_STATES: readonly SetupState[] = ["ok", "attention", "missing", "unknown", "n/a"];

/** A state the server sent, narrowed: a value this studio does not know is
 *  "unknown", never read as settled. */
export function asSetupState(v: string): SetupState {
  return (SETUP_STATES as readonly string[]).includes(v) ? (v as SetupState) : "unknown";
}

export type SetupStepID =
  | "source"
  | "repositories"
  | "triggers"
  | "secrets"
  | "funding"
  | "first_run";

export const SETUP_STEP_ORDER: SetupStepID[] = [
  "source",
  "repositories",
  "triggers",
  "secrets",
  "funding",
  "first_run",
];

type Narrowed<T> = Omit<T, "state"> & { state: SetupState };

export type SetupStepBase = Narrowed<{ state: string; summary: string; error?: string }>;
export type SetupSourceStep = Narrowed<Schemas["SourceStep"]>;
export type SetupRepositoriesStep = Narrowed<Schemas["RepositoriesStep"]>;
export type SetupTriggersStep = Narrowed<Schemas["TriggersStep"]>;
// Older servers do not expose sources; keep that distinct from an empty inventory.
export type SetupSecretsStep = Omit<Narrowed<Schemas["SecretsStep"]>, "sources"> & {
  sources?: Schemas["SecretsStep"]["sources"];
};
export type SetupFundingStep = Narrowed<Schemas["FundingStep"]>;
export type SetupFirstRunStep = Narrowed<Schemas["FirstRunStep"]>;
export type SetupRepo = Schemas["SetupRepo"];
export type SetupSubscription = Schemas["SetupSubscription"];
export type SetupSchedule = Schemas["SetupSchedule"];
export type SetupWebhook = Schemas["SetupWebhook"];
export type SetupBoundSecret = Schemas["SetupBoundSecret"];
export type SetupDanglingBinding = Schemas["SetupDanglingBinding"];
export type SetupSecretOverride = Schemas["SetupSecretOverride"];
export type SetupLastRun = Schemas["SetupRun"];

export type SetupInvocationKind =
  | "forge"
  | "command"
  | "schedule"
  | "board"
  | "keepalive"
  | "connector";

export type BotOrigin = "tenant" | "platform" | "catalog";

export type BotSetup = Omit<
  Schemas["BotSetup"],
  "overall" | "origin" | "source" | "repositories" | "triggers" | "secrets" | "funding" | "first_run"
> & {
  overall: SetupState;
  origin: BotOrigin;
  source: SetupSourceStep;
  repositories: SetupRepositoriesStep;
  triggers: SetupTriggersStep;
  secrets: SetupSecretsStep;
  funding: SetupFundingStep;
  first_run: SetupFirstRunStep;
};

export type BotSetupSummaryEntry = Omit<Schemas["BotSetupSummaryEntry"], "overall"> & {
  overall: SetupState;
};

export type BotSetupSummary = Omit<Schemas["BotSetupSummary"], "bots"> & {
  bots: Record<string, BotSetupSummaryEntry>;
};

export const botSetupKey = (teamID: string, bot: string) => ["bot-setup", teamID, bot] as const;
export const botSetupSummaryKey = (teamID: string) => ["bot-setup-summary", teamID] as const;

// A Go nil slice encodes as null: the lists are made whole here, once, so no
// renderer meets a null where the contract promises a list.
function list<T>(v: T[] | null | undefined): T[] {
  return v ?? [];
}

function asOrigin(v: string): BotOrigin {
  return v === "tenant" || v === "platform" ? v : "catalog";
}

export function normalizeBotSetup(raw: Schemas["BotSetup"]): BotSetup {
  return {
    ...raw,
    overall: asSetupState(raw.overall),
    origin: asOrigin(raw.origin),
    source: { ...raw.source, state: asSetupState(raw.source.state) },
    repositories: {
      ...raw.repositories,
      state: asSetupState(raw.repositories.state),
      repos: list(raw.repositories.repos),
    },
    triggers: {
      ...raw.triggers,
      state: asSetupState(raw.triggers.state),
      declared: list(raw.triggers.declared),
      subscriptions: list(raw.triggers.subscriptions),
      schedules: list(raw.triggers.schedules),
      webhooks: list(raw.triggers.webhooks),
    },
    secrets: {
      ...raw.secrets,
      state: asSetupState(raw.secrets.state),
      required: list(raw.secrets.required),
      optional: list(raw.secrets.optional),
      unbound_optional: list(raw.secrets.unbound_optional),
      bound: list(raw.secrets.bound),
      unbound: list(raw.secrets.unbound),
      dangling: list(raw.secrets.dangling),
      dangling_bindings: list(raw.secrets.dangling_bindings),
      overrides: list(raw.secrets.overrides),
    },
    funding: {
      ...raw.funding,
      state: asSetupState(raw.funding.state),
      warnings: list(raw.funding.warnings),
      wants: list(raw.funding.wants),
      unfunded: list(raw.funding.unfunded),
    },
    first_run: { ...raw.first_run, state: asSetupState(raw.first_run.state) },
  };
}

export async function getBotSetup(teamID: string, bot: string): Promise<BotSetup> {
  const raw = await request<Schemas["BotSetup"]>(
    `/teams/${encodeURIComponent(teamID)}/bots/${encodeURIComponent(bot)}/setup`,
  );
  return normalizeBotSetup(raw);
}

export async function getBotSetupSummary(teamID: string): Promise<BotSetupSummary> {
  const raw = await request<Schemas["BotSetupSummary"]>(
    `/teams/${encodeURIComponent(teamID)}/bots/setup-summary`,
  );
  const bots: Record<string, BotSetupSummaryEntry> = {};
  for (const [name, e] of Object.entries(raw.bots ?? {})) {
    bots[name] = { ...e, overall: asSetupState(e.overall), partial: list(e.partial) };
  }
  return { ...raw, bots };
}

/** Every mutation of the setup flow calls this: the bot's own view and the
 *  list chips are both derived from the stores it just wrote. */
export function invalidateBotSetup(queryClient: QueryClient, teamID: string, bot?: string) {
  void queryClient.invalidateQueries({
    queryKey: bot ? botSetupKey(teamID, bot) : ["bot-setup", teamID],
  });
  void queryClient.invalidateQueries({ queryKey: botSetupSummaryKey(teamID) });
}

/** True when the step needs nothing from the operator. */
export function stepSettled(state: SetupState): boolean {
  return state === "ok" || state === "n/a";
}

export type SetupChip =
  | { kind: "ready" }
  | { kind: "attention"; count: number }
  | { kind: "not-set-up" };

/**
 * The list chip of one bot, from the summary (contract table). Null = no
 * chip: a catalog bot nobody wired says nothing, and a bot the summary does
 * not describe (absent, or the summary failed) is never given a guess.
 */
export function setupChipFor(
  summary: BotSetupSummary | null | undefined,
  bot: string,
  teamBot: boolean,
): SetupChip | null {
  const s = summary?.bots[bot];
  if (!s) return null;
  if (!s.configured) return teamBot ? { kind: "not-set-up" } : null;
  if (s.overall === "ok" || s.overall === "n/a") return { kind: "ready" };
  return { kind: "attention", count: s.attention_count };
}

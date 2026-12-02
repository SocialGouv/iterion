// A bot setup read model for tests: every step ok unless a state is given.
import type { BotSetup, SetupState } from "@/api/botSetup";

export type Steps = Partial<Record<keyof Pick<BotSetup, "source" | "repositories" | "triggers" | "secrets" | "funding" | "first_run">, SetupState>>;

export function setupWith(states: Steps = {}, over: Partial<BotSetup> = {}): BotSetup {
  const st = (k: keyof Steps): SetupState => states[k] ?? "ok";
  return {
    team_id: "t1",
    bot: "triage-bot",
    origin: "tenant",
    overall: "ok",
    attention_count: 0,
    viewer: { can_edit_bots: true, can_manage: true },
    observed_at: "2026-12-01T10:00:00Z",
    source: { state: st("source"), summary: "Team bot v4", editable: true, slug: "triage-bot", version: 4 },
    repositories: {
      state: st("repositories"),
      summary: "1 repository",
      needs_repo: true,
      forge_connections: 1,
      repos: [],
    },
    triggers: {
      state: st("triggers"),
      summary: "2 declared · 1 active",
      declared: [],
      subscriptions: [],
      schedules: [],
      webhooks: [],
    },
    secrets: {
      state: st("secrets"),
      summary: "1 of 2 bound",
      required: [],
      optional: [],
      bound: [],
      unbound: [],
      unbound_optional: [],
      dangling: [],
      dangling_bindings: [],
      overrides: [],
    },
    funding: {
      state: st("funding"),
      summary: "Anthropic key team-prod",
      provider: "anthropic",
      credential_label: "team-prod",
      credential_tier: "team",
      reason: "",
      wants: [],
      unfunded: [],
      warnings: [],
      daily_cap_reached: false,
    },
    first_run: { state: st("first_run"), summary: "Not run yet", window_days: 30 },
    ...over,
  };
}


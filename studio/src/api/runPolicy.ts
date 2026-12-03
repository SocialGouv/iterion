// Run policy — REST client for how a run behaves while it executes (ADR-183):
// one document per level of the configuration cascade, the platform, an
// org, a team and a bot in its team. Mirrors pkg/server/run_policy_routes.go.

import { FeatureUnavailableError, guard404, request } from "./client";

// Mirrors runpolicy.Policy (pkg/runpolicy/policy.go).
export interface RunPolicy {
  /** A Go duration ("15m", "90s"); "0s" parks a human-gate pause at once. */
  human_pause_warm?: string;
}

// Mirrors server.runPolicyView.
export interface RunPolicyView {
  scope: "platform" | "org" | "team" | "bot";
  scope_id: string;
  policy: RunPolicy | null;
  updated_at?: string;
  updated_by?: string;
  effective: {
    human_pause_warm: string;
    /** The level each resolved field comes from ("default" when none sets it). */
    sources: Record<string, string>;
  };
}

// Mirrors server.runPolicyPutReq: an object replaces the level's policy,
// null clears it so the level inherits again.
export interface RunPolicyPut {
  policy: RunPolicy | null;
  expected_updated_at?: string;
}

/** The route of one level; a bot is a level in its team. */
export type RunPolicyLevel =
  | { scope: "platform" }
  | { scope: "org"; orgID: string }
  | { scope: "team"; teamID: string }
  | { scope: "bot"; teamID: string; bot: string };

export function runPolicyPath(level: RunPolicyLevel): string {
  switch (level.scope) {
    case "platform":
      return "/admin/run-policy";
    case "org":
      return `/orgs/${encodeURIComponent(level.orgID)}/run-policy`;
    case "team":
      return `/teams/${encodeURIComponent(level.teamID)}/run-policy`;
    case "bot":
      return `/teams/${encodeURIComponent(level.teamID)}/bots/${encodeURIComponent(level.bot)}/run-policy`;
  }
}

/** The level's view, or null on a backend that predates run policies (404). */
export async function getRunPolicy(level: RunPolicyLevel): Promise<RunPolicyView | null> {
  try {
    return await guard404("run_policy", () => request<RunPolicyView>(runPolicyPath(level)));
  } catch (err) {
    if (err instanceof FeatureUnavailableError) return null;
    throw err;
  }
}

export async function putRunPolicy(level: RunPolicyLevel, body: RunPolicyPut): Promise<RunPolicyView> {
  return request(runPolicyPath(level), { method: "PUT", body: JSON.stringify(body) });
}

/**
 * Whether text is a duration the server accepts for the warm window: a Go
 * duration (one or more number+unit pairs, units ns|us|µs|ms|s|m|h), not
 * negative. The server validates again; this only spares a round trip.
 */
export function isWarmWindow(text: string): boolean {
  const t = text.trim();
  return t === "0" || /^(\d+(\.\d+)?(ns|us|µs|ms|s|m|h))+$/.test(t);
}
